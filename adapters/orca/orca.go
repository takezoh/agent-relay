// Package orca is the adapter for the Orca CLI.
//
// Rules enforced here, from design F1/F3/F7/F11 and the Node prototype:
//   - the CLI is started as an executable plus an argument array, never
//     through a shell, so a bot name or a message body can never become code;
//   - the body goes in on stdin (`--body-file -`), so it is free of argv
//     length and quoting limits;
//   - only `bot:<uuid>` recipients are produced;
//   - `--chat new` is added only when the target is this device's own bot;
//   - `bot tools add` reporting `toolNameTaken` counts as already registered.
package orca

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Timeouts. Every invocation is bounded: the Orca CLI answers in milliseconds,
// so a call that does not answer means the binary is not the CLI (the desktop
// Orca.exe opens a GUI and never returns) or the CLI is wedged. A daemon that
// waits forever stops serving the device, so the bound is part of the contract.
const (
	// DefaultTimeout bounds one CLI invocation unless the caller sets its own.
	DefaultTimeout = 20 * time.Second
	// DefaultSendTimeout bounds `orca orchestration send`. It is longer than the
	// other calls because the CLI hands the message to the running app, but it
	// is still a bound: nobody waits forever.
	DefaultSendTimeout = 120 * time.Second
	// DefaultVersionTimeout bounds the `--version` probe used to tell the CLI
	// from the desktop app. It is deliberately short: the answer is a local
	// process start plus one line of text.
	DefaultVersionTimeout = 3 * time.Second
)

// DefaultCheckTimeout bounds `orca orchestration check`.
const DefaultCheckTimeout = 30 * time.Second

// DefaultToolName is the fixed MCP server name registered with the Bot.
const DefaultToolName = "agent_relay"

// Result is one CLI invocation. A non-zero exit is reported in ExitCode, not
// as a Go error: the caller needs the exit code to classify the outcome.
type Result struct {
	Stdout   []byte
	Stderr   []byte
	ExitCode int
}

// Runner starts a process. It is the seam tests replace with a fake.
type Runner interface {
	Run(ctx context.Context, bin string, args []string, stdin []byte) (Result, error)
}

// ExecRunner runs the real executable. It never uses a shell.
type ExecRunner struct{}

// Run implements Runner.
func (ExecRunner) Run(ctx context.Context, bin string, args []string, stdin []byte) (Result, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	if len(stdin) > 0 {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	// After the context is cancelled the process is killed; wait only briefly
	// for inherited pipes to close so a killed child cannot hold the call open.
	cmd.WaitDelay = 2 * time.Second

	err := cmd.Run()
	res := Result{Stdout: stdout.Bytes(), Stderr: stderr.Bytes()}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
			// A process killed by the context deadline also exits with a
			// signal: report the deadline, or a hung binary would look like a
			// CLI that merely exited non-zero.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return res, ctxErr
			}
			return res, nil
		}
		return res, err
	}
	return res, nil
}

// Outcome classifies a send attempt. It decides whether the daemon may retry:
// only Definite may be retried automatically.
type Outcome int

const (
	// OutcomeDelivered means Orca returned a messageId.
	OutcomeDelivered Outcome = iota
	// OutcomeRefused means the CLI answered with a refusal, so nothing was
	// delivered and a retry cannot duplicate a message.
	OutcomeRefused
	// OutcomeUnknown means the daemon cannot tell whether the message left.
	// It is recorded as `unknown` and never retried automatically.
	OutcomeUnknown
)

// String renders the outcome for logs and records.
func (o Outcome) String() string {
	switch o {
	case OutcomeDelivered:
		return "delivered"
	case OutcomeRefused:
		return "refused"
	case OutcomeUnknown:
		return "unknown"
	default:
		return fmt.Sprintf("outcome(%d)", int(o))
	}
}

// SendError carries the outcome and Orca's own error code.
type SendError struct {
	Outcome   Outcome
	Code      string
	Message   string
	ExitCode  int
	Stderr    string
	Raw       string
	Retryable bool
	Err       error
}

// OutcomeOf reads the classification from an error returned by Send. A nil
// error is OutcomeDelivered; an unrelated error is OutcomeUnknown.
func OutcomeOf(err error) Outcome {
	if err == nil {
		return OutcomeDelivered
	}
	var sendErr *SendError
	if errors.As(err, &sendErr) {
		return sendErr.Outcome
	}
	return OutcomeUnknown
}

func (e *SendError) Error() string {
	parts := []string{"orca send " + e.Outcome.String()}
	if e.Code != "" {
		parts = append(parts, "code="+e.Code)
	}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	if e.Err != nil {
		parts = append(parts, e.Err.Error())
	}
	return strings.Join(parts, ": ")
}

// Unwrap exposes the underlying error.
func (e *SendError) Unwrap() error { return e.Err }

// Errors reported by the adapter.
var (
	ErrUnsafeRecipient = errors.New("recipient must be a bot UUID")
	ErrEmptyBody       = errors.New("message body is empty")
	ErrEmptyBotName    = errors.New("bot name is empty")
	ErrEmptyToolURL    = errors.New("tool URL is empty")
	ErrNoMessageID     = errors.New("orca did not return a messageId")
)

// Bot is one bot from `orca bot list --json`.
//
// Host is the Orca server that owns the bot (`--on <server>`), when the CLI
// reports it. The real `bot list --json` seen so far carries `clients[]`
// (computers) but no per-bot server, so Host is usually empty and the server
// is discovered from the send error instead (see SendDetailed).
type Bot struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Specialty string `json:"specialty,omitempty"`
	Paused    bool   `json:"paused,omitempty"`
	Host      string `json:"-"`
}

// SendRequest is everything `orca orchestration send` needs.
type SendRequest struct {
	BotUUID string
	Subject string
	Body    string
	// ChatNew forces `--chat new`; otherwise it is added when BotUUID is the
	// daemon's own bot (orca refuses to send into its own current chat, F3).
	ChatNew bool
}

// SendResult is the receipt of an accepted send.
type SendResult struct {
	MessageID string
	RequestID string
	// Raw is Orca's stdout, kept for diagnostics (never logged by default).
	Raw string
}

// Mail is one row of `orca orchestration check --json`.
type Mail struct {
	ID         string
	Body       string
	FromHandle string
	RequestID  string
}

// CLI is the Orca CLI adapter.
type CLI struct {
	Bin     string
	Runner  Runner
	Timeout time.Duration
	// SendTimeout bounds `orca orchestration send` (default DefaultSendTimeout).
	SendTimeout time.Duration
	// VersionTimeout bounds the `--version` probe (default DefaultVersionTimeout).
	VersionTimeout time.Duration
	CheckPeriod    time.Duration
	// From is the terminal handle the daemon reports as its sender (F10: a
	// claim, not an authentication).
	From string
	// SelfBotID makes Send add `--chat new` for this device's own bot.
	SelfBotID string
	// MessageType is `--type` (default "question").
	MessageType string
	// ToolName is the fixed MCP server name for EnsureTool.
	ToolName string
	// OrcaOn is the Orca server that owns the target bots (`--on <server>`,
	// e.g. "orca.sbx"). Empty means "discover": from `bot list --json` when it
	// says, otherwise from a one-time retry hinted by the send error.
	OrcaOn string
	// Log receives one-line notes (e.g. which host was resolved). Nil discards.
	Log func(format string, args ...any)

	hostMu    sync.Mutex
	hostCache map[string]string
}

// orcaHostHint finds `use --on <server>` in a refusal message. Last resort: the
// bot list is the preferred source, and this is used at most once per send.
var orcaHostHint = regexp.MustCompile(`--on ([A-Za-z0-9._-]+)`)

func onHintFromError(text string) string {
	m := orcaHostHint.FindStringSubmatch(text)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func (c *CLI) logf(format string, args ...any) {
	if c.Log != nil {
		c.Log(format, args...)
	}
}

// New builds a CLI with the real runner.
func New(bin string) *CLI {
	if strings.TrimSpace(bin) == "" {
		bin = "orca"
	}
	return &CLI{
		Bin:            bin,
		Runner:         ExecRunner{},
		Timeout:        DefaultTimeout,
		SendTimeout:    DefaultSendTimeout,
		VersionTimeout: DefaultVersionTimeout,
		MessageType:    "question",
		ToolName:       DefaultToolName,
	}
}

// BotList runs `orca bot list --json` and parses the snapshot.
func (c *CLI) BotList(ctx context.Context) ([]Bot, error) {
	res, err := c.run(ctx, c.timeout(), []string{"bot", "list", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("orca bot list exited %d: %s", res.ExitCode, firstLine(res.Stderr))
	}
	return ParseBotList(res.Stdout)
}

// Version runs `orca --version` for doctor. A short bound matters here: this is
// also the probe that tells the CLI apart from the desktop app. A
// *TimeoutError means "this binary does not answer like the CLI does".
func (c *CLI) Version(ctx context.Context) (string, error) {
	res, err := c.run(ctx, c.versionTimeout(), []string{"--version"}, nil)
	if err != nil {
		return "", err
	}
	out := strings.TrimSpace(string(res.Stdout))
	if out == "" {
		out = strings.TrimSpace(string(res.Stderr))
	}
	if res.ExitCode != 0 {
		return out, fmt.Errorf("orca --version exited %d", res.ExitCode)
	}
	return out, nil
}

// Send runs `orca orchestration send` and returns Orca's messageId.
func (c *CLI) Send(ctx context.Context, botUUID, subject, body string) (string, error) {
	return c.SendMessage(ctx, SendRequest{BotUUID: botUUID, Subject: subject, Body: body})
}

// SendMessage is Send with the full request.
func (c *CLI) SendMessage(ctx context.Context, req SendRequest) (string, error) {
	result, err := c.SendDetailed(ctx, req)
	if err != nil {
		return "", err
	}
	return result.MessageID, nil
}

// SendDetailed is SendMessage plus the classification of a failure.
func (c *CLI) SendDetailed(ctx context.Context, req SendRequest) (SendResult, error) {
	// A bot may live on another Orca server (`--on <server>`, e.g. "orca.sbx").
	// Without it the CLI refuses the send outright, so resolve it first.
	on := c.resolveHost(ctx, req.BotUUID)

	args, err := c.sendArgs(req, on)
	if err != nil {
		return SendResult{}, err
	}
	result, sendErr := c.classifySend(ctx, args, req.Body)
	if sendErr == nil || on != "" {
		return result, sendErr
	}

	// The refusal may name the server. Retry exactly once with it: a wrong
	// host would otherwise loop forever, and a second refusal is reported as is.
	hint := onHintFromError(sendErr.Error())
	if hint == "" {
		return result, sendErr
	}
	retryArgs, argErr := c.sendArgs(req, hint)
	if argErr != nil {
		return result, sendErr
	}
	c.logf("orca host: %s (from retry)", hint)
	c.rememberHost(hostKey(req.BotUUID), hint)
	return c.classifySend(ctx, retryArgs, req.Body)
}

// classifySend runs one `orca orchestration send` and classifies the answer.
func (c *CLI) classifySend(ctx context.Context, args []string, body string) (SendResult, error) {
	res, runErr := c.run(ctx, c.sendTimeout(), args, []byte(body))
	if runErr != nil {
		if errors.Is(runErr, ErrTimeout) {
			// The CLI was killed mid-call: it may already have delivered.
			return SendResult{}, &SendError{Outcome: OutcomeUnknown, Code: "cli_timeout", Message: runErr.Error(), Err: runErr}
		}
		// The process never ran or could not be waited for: nothing was sent.
		return SendResult{}, &SendError{Outcome: OutcomeRefused, Code: "cli_start_failed", Message: runErr.Error(), Err: runErr, Retryable: true}
	}

	receipt, parseErr := ParseSendReceipt(res.Stdout, res.Stderr)
	if parseErr == nil && receipt.MessageID != "" {
		return SendResult{MessageID: receipt.MessageID, RequestID: receipt.MessageID, Raw: string(res.Stdout)}, nil
	}

	// From here the outcome is either a refusal Orca stated in JSON, or an
	// unknown: the daemon must not guess that nothing was delivered.
	if parseErr != nil && receipt.Code == "" && receipt.Message == "" {
		return SendResult{}, &SendError{
			Outcome:  OutcomeUnknown,
			Code:     "unparseable_receipt",
			Message:  parseErr.Error(),
			ExitCode: res.ExitCode,
			Stderr:   firstLine(res.Stderr),
			Err:      parseErr,
		}
	}
	if res.ExitCode != 0 && receipt.Code == "" && receipt.Message == "" {
		return SendResult{}, &SendError{
			Outcome:  OutcomeUnknown,
			Code:     "nonzero_exit_without_error",
			Message:  fmt.Sprintf("orca exited %d without a JSON error", res.ExitCode),
			ExitCode: res.ExitCode,
			Stderr:   firstLine(res.Stderr),
		}
	}
	code := receipt.Code
	if code == "" {
		code = "send_failed"
	}
	msg := receipt.Message
	if msg == "" {
		msg = firstLine(res.Stderr)
	}
	return SendResult{}, &SendError{
		Outcome:   OutcomeRefused,
		Code:      code,
		Message:   msg,
		ExitCode:  res.ExitCode,
		Stderr:    firstLine(res.Stderr),
		Retryable: true,
		Raw:       string(res.Stdout),
	}
}

// SendArgs builds the argv for `orca orchestration send` with the configured
// server, if any.
func (c *CLI) SendArgs(req SendRequest) ([]string, error) {
	return c.sendArgs(req, strings.TrimSpace(c.OrcaOn))
}

// sendArgs builds the argv for `orca orchestration send` for one server (empty
// means "this computer").
func (c *CLI) sendArgs(req SendRequest, on string) ([]string, error) {
	botUUID := strings.TrimSpace(req.BotUUID)
	if !IsUUID(botUUID) {
		return nil, fmt.Errorf("%w: got %q", ErrUnsafeRecipient, botUUID)
	}
	if strings.TrimSpace(req.Body) == "" {
		return nil, ErrEmptyBody
	}
	messageType := c.MessageType
	if messageType == "" {
		messageType = "question"
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		subject = "Agent Relay message"
	}

	args := []string{
		"orchestration", "send",
		"--to", "bot:" + strings.ToLower(botUUID),
		"--type", messageType,
		"--subject", subject,
		"--body-file", "-",
		"--json",
	}
	if req.ChatNew || (c.SelfBotID != "" && strings.EqualFold(c.SelfBotID, botUUID)) {
		args = append(args, "--chat", "new")
	}
	if from := strings.TrimSpace(c.From); from != "" {
		args = append(args, "--from", from)
	}
	if server := strings.TrimSpace(on); server != "" {
		args = append(args, "--on", server)
	}
	return args, nil
}

// resolveHost decides which Orca server owns the bot: `--orca-on` wins, then
// `bot list --json` if it names one, otherwise nothing (the send error may hint
// one). A bot's answer is cached, including "no host", so the extra CLI call
// happens once per bot and not once per send.
func (c *CLI) resolveHost(ctx context.Context, botUUID string) string {
	if on := strings.TrimSpace(c.OrcaOn); on != "" {
		return on
	}
	key := hostKey(botUUID)
	if host, ok := c.cachedHost(key); ok {
		return host
	}

	bots, err := c.BotList(ctx)
	if err != nil {
		c.rememberHost(key, "")
		return ""
	}
	host := ""
	for _, bot := range bots {
		if strings.EqualFold(bot.ID, botUUID) {
			host = strings.TrimSpace(bot.Host)
			break
		}
	}
	c.rememberHost(key, host)
	if host != "" {
		c.logf("orca host: %s (from bot list)", host)
	}
	return host
}

func hostKey(botUUID string) string { return strings.ToLower(strings.TrimSpace(botUUID)) }

func (c *CLI) cachedHost(key string) (string, bool) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	host, ok := c.hostCache[key]
	return host, ok
}

func (c *CLI) rememberHost(key, host string) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	if c.hostCache == nil {
		c.hostCache = make(map[string]string)
	}
	c.hostCache[key] = host
}

// EnsureTool registers the Local MCP server with one bot. A `toolNameTaken`
// refusal means the registration already exists and is treated as success
// (design F11).
func (c *CLI) EnsureTool(ctx context.Context, botName, toolURL string) error {
	botName = strings.TrimSpace(botName)
	toolURL = strings.TrimSpace(toolURL)
	if botName == "" {
		return ErrEmptyBotName
	}
	if toolURL == "" {
		return ErrEmptyToolURL
	}
	name := c.ToolName
	if name == "" {
		name = DefaultToolName
	}
	args := []string{"bot", "tools", "add", toolURL, "--name", name, "--bot", botName, "--json"}
	res, err := c.run(ctx, c.timeout(), args, nil)
	if err != nil {
		return err
	}
	envelope, parseErr := ParseEnvelope(res.Stdout)
	if parseErr == nil && envelope.OK {
		return nil
	}
	if parseErr == nil && envelope.ToolNameTaken() {
		return nil
	}
	message := "orca refused bot tools add"
	code := ""
	if parseErr == nil {
		code = envelope.ErrorCode()
		if envelope.ErrorMessage() != "" {
			message = envelope.ErrorMessage()
		}
	} else if line := firstLine(res.Stderr); line != "" {
		message = line
	}
	return fmt.Errorf("bot tools add %s: %s (code=%s, exit=%d)", botName, message, code, res.ExitCode)
}

// Check reads this daemon's Orca mailbox without consuming it.
func (c *CLI) Check(ctx context.Context, terminal string) ([]Mail, error) {
	terminal = strings.TrimSpace(terminal)
	if terminal == "" {
		return nil, errors.New("orca terminal handle is empty")
	}
	timeout := c.CheckPeriod
	if timeout <= 0 {
		timeout = DefaultCheckTimeout
	}
	res, err := c.run(ctx, timeout, []string{"orchestration", "check", "--terminal", terminal, "--peek", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("orca orchestration check exited %d: %s", res.ExitCode, firstLine(res.Stderr))
	}
	return ParseMail(res.Stdout)
}

func (c *CLI) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	return c.Timeout
}

func (c *CLI) sendTimeout() time.Duration {
	if c.SendTimeout <= 0 {
		return DefaultSendTimeout
	}
	return c.SendTimeout
}

func (c *CLI) versionTimeout() time.Duration {
	if c.VersionTimeout <= 0 {
		return DefaultVersionTimeout
	}
	return c.VersionTimeout
}

func (c *CLI) run(ctx context.Context, timeout time.Duration, args []string, stdin []byte) (Result, error) {
	if c.Runner == nil {
		c.Runner = ExecRunner{}
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	res, err := c.Runner.Run(ctx, c.Bin, args, stdin)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, &TimeoutError{Timeout: timeout}
		}
		return res, err
	}
	return res, nil
}

// TimeoutError is a CLI call that did not finish in time. The message is fixed
// so a log line always reads the same way; ErrTimeout keeps `errors.Is` useful.
type TimeoutError struct {
	Timeout time.Duration
}

func (e *TimeoutError) Error() string {
	return fmt.Sprintf("orca CLI did not answer within %s", e.Timeout)
}

// Unwrap exposes ErrTimeout.
func (e *TimeoutError) Unwrap() error { return ErrTimeout }

// ErrTimeout marks a CLI invocation that did not finish in time.
var ErrTimeout = errors.New("orca cli timed out")

// IsUUID reports whether s is a UUID (the only recipient form the daemon uses).
func IsUUID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 36 {
		return false
	}
	for i, r := range s {
		switch i {
		case 8, 13, 18, 23:
			if r != '-' {
				return false
			}
		default:
			isDigit := r >= '0' && r <= '9'
			isHex := (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')
			if !isDigit && !isHex {
				return false
			}
		}
	}
	return true
}

// SendReceipt is the parsed send answer.
type SendReceipt struct {
	MessageID string
	Code      string
	Message   string
}

// ParseSendReceipt extracts messageId or Orca's error from send output.
func ParseSendReceipt(stdout, stderr []byte) (SendReceipt, error) {
	var out SendReceipt
	envelope, err := ParseEnvelope(stdout)
	if err != nil {
		return out, err
	}
	if envelope.OK {
		var result struct {
			MessageID string `json:"messageId"`
		}
		if err := envelope.ResultOf(&result); err != nil {
			return out, fmt.Errorf("orca send result: %w", err)
		}
		if result.MessageID == "" {
			return out, ErrNoMessageID
		}
		out.MessageID = result.MessageID
		return out, nil
	}
	out.Code = envelope.ErrorCode()
	out.Message = envelope.ErrorMessage()
	if out.Code == "" && out.Message == "" {
		out.Message = firstLine(stderr)
	}
	return out, nil
}

// Envelope is the CLI's standard JSON answer.
type Envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Data struct {
		BotFailure struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"botFailure"`
	} `json:"data"`
}

// ParseEnvelope extracts the CLI's JSON document, skipping any leading
// warnings printed before it.
func ParseEnvelope(stdout []byte) (Envelope, error) {
	var envelope Envelope
	text := strings.TrimSpace(string(stdout))
	if text == "" {
		return envelope, errors.New("orca printed nothing")
	}
	start := strings.Index(text, "{")
	end := strings.LastIndex(text, "}")
	if start < 0 || end <= start {
		return envelope, errors.New("orca did not print JSON")
	}
	if err := json.Unmarshal([]byte(text[start:end+1]), &envelope); err != nil {
		return envelope, fmt.Errorf("orca printed invalid JSON: %w", err)
	}
	return envelope, nil
}

// ResultOf decodes the result object into out.
func (e Envelope) ResultOf(out any) error {
	if len(e.Result) == 0 || string(e.Result) == "null" {
		return nil
	}
	return json.Unmarshal(e.Result, out)
}

// ErrorCode returns Orca's most specific error code.
func (e Envelope) ErrorCode() string {
	if code := strings.TrimSpace(e.Data.BotFailure.Code); code != "" {
		return code
	}
	return strings.TrimSpace(e.Error.Code)
}

// ErrorMessage returns Orca's error message, preferring the bot failure one.
func (e Envelope) ErrorMessage() string {
	if msg := strings.TrimSpace(e.Data.BotFailure.Message); msg != "" {
		return msg
	}
	return strings.TrimSpace(e.Error.Message)
}

// ToolNameTaken reports whether the CLI refused because the name is in use.
func (e Envelope) ToolNameTaken() bool {
	for _, s := range []string{e.Data.BotFailure.Code, e.Error.Code, e.Data.BotFailure.Message, e.Error.Message} {
		if strings.Contains(s, "toolNameTaken") {
			return true
		}
	}
	return false
}

// ParseBotList parses `orca bot list --json` output.
func ParseBotList(stdout []byte) ([]Bot, error) {
	envelope, err := ParseEnvelope(stdout)
	if err != nil {
		return nil, err
	}
	var result struct {
		Bots []jsonBot `json:"bots"`
	}
	if err := envelope.ResultOf(&result); err != nil {
		return nil, fmt.Errorf("orca bot list: %w", err)
	}
	bots := make([]Bot, 0, len(result.Bots))
	for _, b := range result.Bots {
		if strings.TrimSpace(b.ID) == "" || strings.TrimSpace(b.Name) == "" {
			continue
		}
		bots = append(bots, Bot{ID: b.ID, Name: b.Name, Specialty: b.Specialty, Paused: b.Paused, Host: b.host()})
	}
	return bots, nil
}

type jsonBot struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Specialty string `json:"specialty"`
	Paused    bool   `json:"paused"`
	// The CLI has not been seen to publish a per-bot server; accept the
	// plausible spellings so a future one is used instead of guessed.
	Server      string `json:"server"`
	On          string `json:"on"`
	Host        string `json:"host"`
	Environment string `json:"environment"`
}

// host is the Orca server this bot lives on, if the CLI reports one.
func (b jsonBot) host() string {
	for _, value := range []string{b.Server, b.On, b.Host, b.Environment} {
		if s := strings.TrimSpace(value); s != "" {
			return s
		}
	}
	return ""
}

// ParseMail parses `orca orchestration check --peek --json` output. The
// payload is decoded to find payload.requestId (design F4/F9).
func ParseMail(stdout []byte) ([]Mail, error) {
	envelope, err := ParseEnvelope(stdout)
	if err != nil {
		return nil, err
	}
	var result struct {
		Messages []jsonMail `json:"messages"`
	}
	if err := envelope.ResultOf(&result); err != nil {
		return nil, fmt.Errorf("orca orchestration check: %w", err)
	}
	mail := make([]Mail, 0, len(result.Messages))
	for _, row := range result.Messages {
		mail = append(mail, Mail{
			ID:         row.ID,
			Body:       row.Body,
			FromHandle: row.FromHandle,
			RequestID:  requestIDOf(row.Payload),
		})
	}
	return mail, nil
}

type jsonMail struct {
	ID         string          `json:"id"`
	Body       string          `json:"body"`
	FromHandle string          `json:"from_handle"`
	Payload    json.RawMessage `json:"payload"`
}

func requestIDOf(payload json.RawMessage) string {
	if len(payload) == 0 {
		return ""
	}
	// The CLI prints payload either as an object or as a JSON string.
	var asObject struct {
		RequestID string `json:"requestId"`
	}
	if err := json.Unmarshal(payload, &asObject); err == nil && asObject.RequestID != "" {
		return asObject.RequestID
	}
	var asString string
	if err := json.Unmarshal(payload, &asString); err == nil && asString != "" {
		var inner struct {
			RequestID string `json:"requestId"`
		}
		if err := json.Unmarshal([]byte(asString), &inner); err == nil {
			return inner.RequestID
		}
	}
	return ""
}

func firstLine(raw []byte) string {
	text := strings.TrimSpace(string(raw))
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		text = strings.TrimSpace(text[:i])
	}
	if len(text) > 500 {
		text = text[:500] + "…"
	}
	return text
}
