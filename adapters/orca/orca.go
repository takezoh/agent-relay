// Package orca is the adapter for the Orca CLI (OrcaCliAdapter).
//
// Everything Orca-specific about delivery lives here, and nowhere else in the
// daemon (design 2.1):
//
//   - optional child environment sanitisation detaches the CLI from the
//     daemon's inherited agent session or terminal;
//   - `--from <handle>` is passed only when one is configured;
//   - `--on <server>` is resolved from `bot list --json`, or learned once from
//     the refusal that names it, and then cached;
//   - failures are classified into typed reasons (no_active_sender_terminal,
//     consumer_fenced, on_required, timeout, not_found, ...) instead of a code
//     string the caller has to parse.
//
// Rules kept from design F1/F3/F7/F11 and the Node prototype:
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
	"os"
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

// EnvRunner is a Runner that also receives the child process environment. The
// adapter selects it before calling; a fake implements this interface
// to reproduce the CLI's refusal to run inside another agent session
// (`consumer_fenced`) and to check that a retry really dropped the variable.
type EnvRunner interface {
	Runner
	RunEnv(ctx context.Context, bin string, args []string, stdin []byte, env []string) (Result, error)
}

// SessionEnv lists the Orca variables that bind a process to an agent session
// or to one terminal. A daemon that inherits them is treated as a different
// caller by the CLI: `--from` is then refused with `consumer_fenced`
// (measured, see docs/design/verify-*). Explicit sanitisation drops them.
var SessionEnv = []string{
	"ORCA_AGENT_SESSION_ID",
	"ORCA_TERMINAL_HANDLE",
	"ORCA_CHAT_SCRATCH_DIR",
}

// SanitizeEnv returns environ without SessionEnv. Names are compared without
// case because Windows environment names are case-insensitive.
func SanitizeEnv(environ []string) []string {
	return filterEnv(environ, func(name string) bool {
		for _, drop := range SessionEnv {
			if strings.EqualFold(name, drop) {
				return false
			}
		}
		return true
	})
}

// SanitizeEnvAll returns environ without any ORCA_* variable. It is the single
// retry after `consumer_fenced`: if a session-bearing variable the list above
// does not know about is the cause, removing the whole namespace settles it. A
// second refusal is reported, never retried again.
func SanitizeEnvAll(environ []string) []string {
	return filterEnv(environ, func(name string) bool {
		return !strings.HasPrefix(strings.ToUpper(name), "ORCA_")
	})
}

// filterEnv keeps the entries whose variable name keep() accepts.
func filterEnv(environ []string, keep func(name string) bool) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if keep(name) {
			out = append(out, entry)
		}
	}
	return out
}

// ExecRunner runs the real executable. It never uses a shell.
type ExecRunner struct{}

// Run implements Runner with the inherited environment.
func (e ExecRunner) Run(ctx context.Context, bin string, args []string, stdin []byte) (Result, error) {
	return e.RunEnv(ctx, bin, args, stdin, nil)
}

// RunEnv implements EnvRunner: env is the child's whole environment.
func (ExecRunner) RunEnv(ctx context.Context, bin string, args []string, stdin []byte, env []string) (Result, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	if env != nil {
		cmd.Env = env
	}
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

// Reason is the typed reason a send did not happen. The daemon logs it, uses
// it as the nack code when Orca only said `runtime_error`, and decides from it
// whether one bounded retry is worth it. It replaces reading the English text
// of a refusal.
type Reason string

// Delivery failure reasons. The first five are the ones measured on the real
// CLI; the rest keep the pre-existing classifications.
const (
	// ReasonNoActiveSenderTerminal: the CLI wants a sender terminal/session and
	// the daemon has none (`--from` unset). Nothing to retry: set the handle.
	ReasonNoActiveSenderTerminal Reason = "no_active_sender_terminal"
	// ReasonConsumerFenced: the CLI saw another caller's session and fenced the
	// daemon out. One retry with every ORCA_* variable removed is allowed.
	ReasonConsumerFenced Reason = "consumer_fenced"
	// ReasonOnRequired: the bot lives on another Orca server, so `--on <server>`
	// is required. The refusal names it; the adapter retries once with it.
	ReasonOnRequired Reason = "on_required"
	// ReasonTimeout: the CLI did not answer in time. It may have delivered, so
	// the outcome is unknown and nothing is retried.
	ReasonTimeout Reason = "timeout"
	// ReasonNotFound: Orca has no such bot (any more).
	ReasonNotFound Reason = "not_found"
	// ReasonStartFailed: the executable never ran, so nothing was sent.
	ReasonStartFailed Reason = "cli_start_failed"
	// ReasonUnparseable: the CLI answered with something the adapter cannot read.
	ReasonUnparseable Reason = "unparseable_receipt"
	// ReasonRefused: Orca stated a refusal that fits none of the reasons above.
	ReasonRefused Reason = "refused"
	// ReasonUnknown: the outcome cannot be told.
	ReasonUnknown Reason = "unknown"
)

// String renders the reason.
func (r Reason) String() string { return string(r) }

// ClassifyReason maps Orca's error code and message to a typed reason.
func ClassifyReason(code, message string) Reason {
	text := strings.ToLower(code + " " + message)
	switch {
	case strings.Contains(text, string(ReasonNoActiveSenderTerminal)):
		return ReasonNoActiveSenderTerminal
	case strings.Contains(text, string(ReasonConsumerFenced)) ||
		(strings.Contains(text, "consumer") && strings.Contains(text, "fenc")):
		return ReasonConsumerFenced
	case onHintFromError(code+" "+message) != "":
		// The refusal names the server: this is the `--on` case, not a plain
		// "no such bot".
		return ReasonOnRequired
	case strings.Contains(text, "no bot") || strings.Contains(text, "not found") ||
		strings.Contains(text, "unknown bot") || strings.Contains(text, "no such bot"):
		return ReasonNotFound
	default:
		return ReasonRefused
	}
}

// SendError carries the outcome and Orca's own error code.
type SendError struct {
	Outcome Outcome
	// Reason is the typed classification (see ClassifyReason).
	Reason    Reason
	Code      string
	Message   string
	ExitCode  int
	Stderr    string
	Raw       string
	Retryable bool
	Err       error
}

// ReasonOf reads the typed reason from an error returned by Send. An error
// without a SendError is unknown (the daemon must not guess).
func ReasonOf(err error) Reason {
	if err == nil {
		return ""
	}
	var sendErr *SendError
	if errors.As(err, &sendErr) {
		return sendErr.Reason
	}
	if errors.Is(err, ErrTimeout) {
		return ReasonTimeout
	}
	return ReasonUnknown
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
	if e.Reason != "" {
		parts = append(parts, "reason="+string(e.Reason))
	}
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
	ErrUnsafeChat      = errors.New(`chat must be "new" or a chat UUID`)
	ErrEmptyBody       = errors.New("message body is empty")
	ErrEmptyBotName    = errors.New("bot name is empty")
	ErrEmptyToolURL    = errors.New("tool URL is empty")
	ErrNoMessageID     = errors.New("orca did not return a messageId")
)

// Bot is one bot from `orca bot list --json`.
//
// Host is the selector to pass as `--on` when Orca reports a paired server.
type Bot struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Specialty     string `json:"specialty,omitempty"`
	Paused        bool   `json:"paused,omitempty"`
	Host          string `json:"-"`
	invalidServer bool
}

// SendRequest is everything `orca orchestration send` needs.
type SendRequest struct {
	BotUUID string
	Subject string
	Body    string
	// IdempotencyKey makes the send safe to repeat. The adapter turns it (with
	// the server it sends to) into the UUID passed as `--retry-request`: Orca
	// keys the send by it, so a repeat replays the first outcome instead of
	// delivering again. Empty sends without one.
	IdempotencyKey string
	// ChatNew forces `--chat new`; otherwise it is added when BotUUID is the
	// daemon's own bot (orca refuses to send into its own current chat, F3).
	ChatNew bool
	// Chat picks the bot's chat: ChatNew ("new") starts one, titled from the
	// subject, and a chat id (from `orca bot chats`, or SendResult.ChatID of
	// an earlier send) lands the message in that chat. Empty leaves it to Orca
	// (the bot's Home chat). With a chat the send asks for Orca's full record,
	// which is the only answer that names the chat.
	Chat string
}

// ChatNew is SendRequest.Chat for "start a new chat".
const ChatNew = "new"

// ChatGoneCode is Orca's refusal of `--chat <id>` for a chat the bot no longer
// has. Nothing was sent.
const ChatGoneCode = "bot_chat_not_found"

// IsChatGone reports whether a send was refused because the chat it named is
// gone, so the caller may start a new one without risking a second delivery.
func IsChatGone(err error) bool {
	var sendErr *SendError
	return errors.As(err, &sendErr) && sendErr.Outcome == OutcomeRefused && sendErr.Code == ChatGoneCode
}

// SendResult is the receipt of an accepted send.
type SendResult struct {
	MessageID string
	RequestID string
	// ChatID is the bot chat the message landed in, when Orca said so (a send
	// with SendRequest.Chat). Empty when Orca did not name it.
	ChatID string
	// Raw is Orca's stdout, kept for diagnostics (never logged by default).
	Raw string
}

// OrcaCliAdapter is the Orca CLI adapter: the one place that knows how the CLI
// wants to be invoked and how its refusals are to be read.
type OrcaCliAdapter struct {
	Bin     string
	Runner  Runner
	Timeout time.Duration
	// SendTimeout bounds `orca orchestration send` (default DefaultSendTimeout).
	SendTimeout time.Duration
	// VersionTimeout bounds the `--version` probe (default DefaultVersionTimeout).
	VersionTimeout time.Duration
	// From is the terminal handle the daemon reports as its sender (F10: a
	// claim, not an authentication). Empty means `--from` is omitted.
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
	// DirectOnly says the bots this adapter sends to are held by the Orca it runs
	// against. The adapter then never adds `--on` and never looks up a server:
	// the fleet has already chosen the executor that holds the bot directly.
	DirectOnly bool
	// SanitizeEnvironment detaches CLI calls from the inherited Orca session.
	SanitizeEnvironment bool
	// Environ supplies the inherited environment (default os.Environ).
	Environ func() []string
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

func (c *OrcaCliAdapter) logf(format string, args ...any) {
	if c.Log != nil {
		c.Log(format, args...)
	}
}

// New builds an OrcaCliAdapter with the real runner.
func New(bin string) *OrcaCliAdapter {
	if strings.TrimSpace(bin) == "" {
		bin = "orca"
	}
	return &OrcaCliAdapter{
		Bin:            bin,
		Runner:         ExecRunner{},
		Timeout:        DefaultTimeout,
		SendTimeout:    DefaultSendTimeout,
		VersionTimeout: DefaultVersionTimeout,
		MessageType:    "question",
		ToolName:       DefaultToolName,
	}
}

// ErrRuntimeUnavailable is the CLI's answer when no Orca app runs where the CLI
// runs (its JSON error code `runtime_unavailable`). An executor that gives this
// answer holds no Bots; it is not a fault in the executor.
var ErrRuntimeUnavailable = errors.New("orca is not running where the CLI runs")

// CLIError is a CLI call that exited non-zero. ExitCode is the process exit
// status. Code and Message are the CLI's own JSON error when it printed one on
// stdout; otherwise Message is the first line of what it printed on stderr or
// stdout.
type CLIError struct {
	Command  string
	ExitCode int
	Code     string
	Message  string
}

// Error renders the failure with its exit status and the CLI's own words.
func (e *CLIError) Error() string {
	text := fmt.Sprintf("orca %s exited %d", e.Command, e.ExitCode)
	if e.Code != "" {
		text += " (" + e.Code + ")"
	}
	return text + ": " + e.Message
}

// Is makes a `runtime_unavailable` failure match ErrRuntimeUnavailable.
func (e *CLIError) Is(target error) bool {
	return target == ErrRuntimeUnavailable && e.Code == "runtime_unavailable"
}

// failureOf reads a non-zero answer of the CLI. The JSON error on stdout is
// preferred, then stderr, then stdout as text, so a process that exits 1 with
// its reason only on stdout is not reported with an empty message.
func failureOf(command string, exitCode int, stdout, stderr []byte) *CLIError {
	failure := &CLIError{Command: command, ExitCode: exitCode}
	var answer struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(bytes.TrimSpace(stdout), &answer) == nil && answer.Error != nil {
		failure.Code = answer.Error.Code
		failure.Message = answer.Error.Message
	}
	for _, raw := range [][]byte{stderr, stdout} {
		if failure.Message != "" {
			break
		}
		failure.Message = firstLine(raw)
	}
	if failure.Message == "" {
		failure.Message = "no output"
	}
	return failure
}

// BotList runs `orca bot list --json` and parses the snapshot. A non-zero exit
// is a *CLIError, so the caller can log the exit status and the CLI's reason.
func (c *OrcaCliAdapter) BotList(ctx context.Context) ([]Bot, error) {
	res, err := c.run(ctx, c.timeout(), []string{"bot", "list", "--json"}, nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, failureOf("bot list", res.ExitCode, res.Stdout, res.Stderr)
	}
	return ParseBotList(res.Stdout)
}

// Version runs `orca --version` for doctor. A short bound matters here: this is
// also the probe that tells the CLI apart from the desktop app. A
// *TimeoutError means "this binary does not answer like the CLI does".
func (c *OrcaCliAdapter) Version(ctx context.Context) (string, error) {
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
func (c *OrcaCliAdapter) Send(ctx context.Context, botUUID, subject, body string) (string, error) {
	return c.SendMessage(ctx, SendRequest{BotUUID: botUUID, Subject: subject, Body: body})
}

// SendMessage is Send with the full request.
func (c *OrcaCliAdapter) SendMessage(ctx context.Context, req SendRequest) (string, error) {
	result, err := c.SendDetailed(ctx, req)
	if err != nil {
		return "", err
	}
	return result.MessageID, nil
}

// SendDetailed is SendMessage plus the classification of a failure.
//
// At most two bounded retries happen, each for one measured cause and never in a
// loop: a `consumer_fenced` refusal is retried once with every ORCA_* variable
// removed, and an `on_required` refusal is retried once with the server the
// refusal names. Everything else is reported as is.
func (c *OrcaCliAdapter) SendDetailed(ctx context.Context, req SendRequest) (SendResult, error) {
	// A bot may live on another Orca server (`--on <server>`, e.g. "orca.sbx").
	// Without it the CLI refuses the send outright, so resolve it first.
	on, err := c.resolveHost(ctx, req.BotUUID)
	if err != nil {
		return SendResult{}, &SendError{Outcome: OutcomeRefused, Reason: ReasonRefused, Code: "invalid_bot_server", Message: err.Error()}
	}

	args, err := c.sendArgs(req, on)
	if err != nil {
		return SendResult{}, err
	}
	env := c.commandEnv()
	result, sendErr := c.classifySend(ctx, args, req.Body, env)
	if sendErr == nil {
		return result, nil
	}

	// consumer_fenced: the CLI saw the daemon as another caller. One retry with
	// the whole ORCA_* namespace removed decides whether an inherited variable
	// is the cause; a second fence is reported, never retried again.
	if c.SanitizeEnvironment && ReasonOf(sendErr) == ReasonConsumerFenced {
		c.logf("orca: consumer_fenced; retrying once with every ORCA_* variable removed")
		env = SanitizeEnvAll(env)
		result, sendErr = c.classifySend(ctx, args, req.Body, env)
		if sendErr == nil {
			return result, nil
		}
	}

	// on_required: the refusal may name the server. Retry exactly once with it.
	if on == "" && ReasonOf(sendErr) == ReasonOnRequired {
		if hint := onHintFromError(sendErr.Error()); hint != "" {
			retryArgs, argErr := c.sendArgs(req, hint)
			if argErr == nil {
				c.logf("orca host: %s (from retry)", hint)
				c.rememberHost(hostKey(req.BotUUID), hint)
				return c.classifySend(ctx, retryArgs, req.Body, env)
			}
		}
	}
	return result, sendErr
}

// classifySend runs one `orca orchestration send` and classifies the answer.
func (c *OrcaCliAdapter) classifySend(ctx context.Context, args []string, body string, env []string) (SendResult, error) {
	res, runErr := c.exec(ctx, c.sendTimeout(), args, []byte(body), env)
	if runErr != nil {
		if errors.Is(runErr, ErrTimeout) {
			// The CLI was killed mid-call: it may already have delivered.
			return SendResult{}, &SendError{Outcome: OutcomeUnknown, Reason: ReasonTimeout, Code: "cli_timeout", Message: runErr.Error(), Err: runErr}
		}
		// The process never ran or could not be waited for: nothing was sent.
		return SendResult{}, &SendError{Outcome: OutcomeRefused, Reason: ReasonStartFailed, Code: "cli_start_failed", Message: runErr.Error(), Err: runErr, Retryable: true}
	}

	receipt, parseErr := ParseSendReceipt(res.Stdout, res.Stderr)
	if parseErr == nil && receipt.MessageID != "" {
		return SendResult{MessageID: receipt.MessageID, RequestID: receipt.MessageID, ChatID: receipt.ChatID, Raw: string(res.Stdout)}, nil
	}

	// From here the outcome is either a refusal Orca stated in JSON, or an
	// unknown: the daemon must not guess that nothing was delivered.
	if parseErr != nil && receipt.Code == "" && receipt.Message == "" {
		return SendResult{}, &SendError{
			Outcome:  OutcomeUnknown,
			Reason:   ReasonUnparseable,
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
			Reason:   ReasonUnknown,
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
	reason := ClassifyReason(code, msg)
	// `runtime_error` (and the placeholder above) say nothing an operator can
	// act on: the typed reason becomes the code the daemon reports.
	if code == "runtime_error" || code == "send_failed" {
		code = string(reason)
	}
	return SendResult{}, &SendError{
		Outcome:   OutcomeRefused,
		Reason:    reason,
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
func (c *OrcaCliAdapter) SendArgs(req SendRequest) ([]string, error) {
	return c.sendArgs(req, strings.TrimSpace(c.OrcaOn))
}

// sendArgs builds the argv for `orca orchestration send` for one server (empty
// means "this computer").
func (c *OrcaCliAdapter) sendArgs(req SendRequest, on string) ([]string, error) {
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
	switch chat := strings.ToLower(strings.TrimSpace(req.Chat)); {
	case chat == ChatNew:
		args = append(args, "--chat", ChatNew, "--full")
	case chat != "":
		if !IsUUID(chat) {
			return nil, fmt.Errorf("%w: got %q", ErrUnsafeChat, req.Chat)
		}
		args = append(args, "--chat", chat, "--full")
	case req.ChatNew || (c.SelfBotID != "" && strings.EqualFold(c.SelfBotID, botUUID)):
		args = append(args, "--chat", ChatNew)
	}
	if from := strings.TrimSpace(c.From); from != "" {
		args = append(args, "--from", from)
	}
	if server := strings.TrimSpace(on); server != "" {
		args = append(args, "--on", server)
	}
	if key := strings.TrimSpace(req.IdempotencyKey); key != "" {
		args = append(args, "--retry-request", RetryRequestID(key, on))
	}
	return args, nil
}

// resolveHost decides which Orca server owns the bot: `--orca-on` wins, then
// `bot list --json` if it names one, otherwise nothing (the send error may hint
// one). A bot's answer is cached, including "no host", so the extra CLI call
// happens once per bot and not once per send.
func (c *OrcaCliAdapter) resolveHost(ctx context.Context, botUUID string) (string, error) {
	if on := strings.TrimSpace(c.OrcaOn); on != "" {
		return on, nil
	}
	if c.DirectOnly {
		return "", nil
	}
	key := hostKey(botUUID)
	if host, ok := c.cachedHost(key); ok {
		return host, nil
	}

	bots, err := c.BotList(ctx)
	if err != nil {
		c.rememberHost(key, "")
		return "", nil
	}
	host := ""
	found := false
	for _, bot := range bots {
		if !strings.EqualFold(bot.ID, botUUID) {
			continue
		}
		if bot.invalidServer || (found && bot.Host != host) {
			return "", fmt.Errorf("orca bot list did not identify a unique server selector for bot %s", botUUID)
		}
		host, found = bot.Host, true
	}
	c.rememberHost(key, host)
	if host != "" {
		c.logf("orca host: %s (from bot list)", host)
	}
	return host, nil
}

func hostKey(botUUID string) string { return strings.ToLower(strings.TrimSpace(botUUID)) }

func (c *OrcaCliAdapter) cachedHost(key string) (string, bool) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	host, ok := c.hostCache[key]
	return host, ok
}

func (c *OrcaCliAdapter) rememberHost(key, host string) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	if c.hostCache == nil {
		c.hostCache = make(map[string]string)
	}
	c.hostCache[key] = host
}

// EnsureTool makes the bot's own tool named ToolName point at toolURL. It reads
// the bot's tools first (`bot tools --bot <name> --json`): a tool already at the
// same URL is left alone, a tool at another URL is removed and added again, and a
// missing one is added. See PlanTool for the decision.
//
// When the list fails in Orca's live tool check rather than in the registration
// store (ListUnavailable), the tool is registered without it: add, and replace
// when the name is taken. That costs a remove and an add when the registration
// was already right, and it never leaves a bot unregistered because Claude Code
// could not be started or stopped for a status check relayd does not need.
func (c *OrcaCliAdapter) EnsureTool(ctx context.Context, botName, toolURL string) error {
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
	own, err := c.ownTools(ctx, botName)
	if err != nil {
		if !ListUnavailable(err) {
			return err
		}
		// The list failed in Orca's live tool check, not in the registration
		// store (see ListUnavailable). Register without it.
		c.logf("bot tools %s: the tool list is unavailable (%v); registering %s without it", botName, err, name)
		return c.ensureWithoutList(ctx, botName, name, toolURL)
	}
	switch PlanTool(own, name, toolURL) {
	case ToolKeep:
		return nil
	case ToolAdd:
		// A toolNameTaken here means the list was stale (another start registered
		// it meanwhile): the registration exists, so it counts as done (F11).
		_, err := c.addTool(ctx, botName, name, toolURL, false)
		return err
	default:
		return c.replaceTool(ctx, botName, name, toolURL)
	}
}

// ensureWithoutList registers the tool when its current URL cannot be read. It
// removes the name first and then adds it, so the outcome never depends on
// recognising Orca's "name taken" refusal: Orca has reported it as a
// `toolNameTaken` code in different places across releases, and as only the
// sentence "This bot already has a tool named <name>." (Windows host, Orca
// desktop, 2026-12-10). A failed remove is expected when no tool of that name
// exists, so it is not an error by itself; the add decides, and its error
// carries the remove's for diagnosis. Nothing is logged as a warning here.
func (c *OrcaCliAdapter) ensureWithoutList(ctx context.Context, botName, name, toolURL string) error {
	rmErr := c.removeTool(ctx, botName, name)
	if _, err := c.addTool(ctx, botName, name, toolURL, true); err != nil {
		if rmErr != nil {
			return fmt.Errorf("%w (the remove before it: %v)", err, rmErr)
		}
		return err
	}
	return nil
}

// replaceTool removes the registration of name and adds it at toolURL. A
// toolNameTaken after the removal means the old registration is still there, so
// it is an error here, not success.
func (c *OrcaCliAdapter) replaceTool(ctx context.Context, botName, name, toolURL string) error {
	if err := c.removeTool(ctx, botName, name); err != nil {
		return err
	}
	_, err := c.addTool(ctx, botName, name, toolURL, true)
	return err
}

// ownTools lists the bot's own tools (not the inherited ones) with their URLs.
func (c *OrcaCliAdapter) ownTools(ctx context.Context, botName string) ([]OwnTool, error) {
	res, err := c.run(ctx, c.timeout(), []string{"bot", "tools", "--bot", botName, "--json"}, nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		if failure := failureOf("bot tools", res.ExitCode, res.Stdout, res.Stderr); failure.Code != "" {
			// The CLI's own JSON error, typed so ListUnavailable can read its code.
			return nil, fmt.Errorf("bot tools %s: %w", botName, failure)
		}
	}
	own, parseErr := ParseOwnTools(res.Stdout)
	if parseErr != nil {
		if line := firstLine(res.Stderr); line != "" {
			return nil, fmt.Errorf("bot tools %s: %s (exit=%d)", botName, line, res.ExitCode)
		}
		return nil, fmt.Errorf("bot tools %s: %w (exit=%d)", botName, parseErr, res.ExitCode)
	}
	return own, nil
}

// addTool runs `bot tools add`. strict says a toolNameTaken refusal is an error;
// otherwise it is reported as taken, with no error.
func (c *OrcaCliAdapter) addTool(ctx context.Context, botName, name, toolURL string, strict bool) (taken bool, err error) {
	args := []string{"bot", "tools", "add", toolURL, "--name", name, "--bot", botName, "--json"}
	res, err := c.run(ctx, c.timeout(), args, nil)
	if err != nil {
		return false, err
	}
	envelope, parseErr := ParseEnvelope(res.Stdout)
	if parseErr == nil && envelope.OK {
		return false, nil
	}
	if parseErr == nil && envelope.ToolNameTaken() && !strict {
		return true, nil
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
	return false, fmt.Errorf("bot tools add %s: %s (code=%s, exit=%d)", botName, message, code, res.ExitCode)
}

// removeTool runs `bot tools rm <name> --bot <bot>`.
func (c *OrcaCliAdapter) removeTool(ctx context.Context, botName, name string) error {
	args := []string{"bot", "tools", "rm", name, "--bot", botName, "--json"}
	res, err := c.run(ctx, c.timeout(), args, nil)
	if err != nil {
		return err
	}
	envelope, parseErr := ParseEnvelope(res.Stdout)
	if parseErr == nil && envelope.OK {
		return nil
	}
	message := "orca refused bot tools rm"
	if parseErr == nil && envelope.ErrorMessage() != "" {
		message = envelope.ErrorMessage()
	} else if line := firstLine(res.Stderr); line != "" {
		message = line
	}
	return fmt.Errorf("bot tools rm %s %s: %s (exit=%d)", botName, name, message, res.ExitCode)
}

func (c *OrcaCliAdapter) timeout() time.Duration {
	if c.Timeout <= 0 {
		return DefaultTimeout
	}
	return c.Timeout
}

func (c *OrcaCliAdapter) sendTimeout() time.Duration {
	if c.SendTimeout <= 0 {
		return DefaultSendTimeout
	}
	return c.SendTimeout
}

func (c *OrcaCliAdapter) versionTimeout() time.Duration {
	if c.VersionTimeout <= 0 {
		return DefaultVersionTimeout
	}
	return c.VersionTimeout
}

func (c *OrcaCliAdapter) commandEnv() []string {
	env := os.Environ()
	if c.Environ != nil {
		env = c.Environ()
	}
	if c.SanitizeEnvironment {
		return SanitizeEnv(env)
	}
	return env
}

func (c *OrcaCliAdapter) run(ctx context.Context, timeout time.Duration, args []string, stdin []byte) (Result, error) {
	return c.exec(ctx, timeout, args, stdin, c.commandEnv())
}

// exec runs one CLI call with an explicit environment. When the runner knows
// about environments (EnvRunner) it receives them; otherwise the call falls
// back to Runner.Run, so an old fake keeps working.
func (c *OrcaCliAdapter) exec(ctx context.Context, timeout time.Duration, args []string, stdin []byte, env []string) (Result, error) {
	runner := c.Runner
	if runner == nil {
		runner = ExecRunner{}
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var (
		res Result
		err error
	)
	if envRunner, ok := runner.(EnvRunner); ok {
		res, err = envRunner.RunEnv(ctx, c.Bin, args, stdin, env)
	} else {
		res, err = runner.Run(ctx, c.Bin, args, stdin)
	}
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
	// ChatID is the bot chat named by the full record's message.to_handle.
	ChatID  string
	Code    string
	Message string
}

// ParseSendReceipt extracts messageId or Orca's error from send output.
func ParseSendReceipt(stdout, stderr []byte) (SendReceipt, error) {
	var out SendReceipt
	envelope, err := ParseEnvelope(stdout)
	if err != nil {
		return out, err
	}
	if envelope.OK {
		// The concise view has messageId; the full record (--full) has the
		// message itself, whose to_handle names the chat it landed in.
		var result struct {
			MessageID string `json:"messageId"`
			Message   struct {
				ID       string `json:"id"`
				ToHandle string `json:"to_handle"`
			} `json:"message"`
		}
		if err := envelope.ResultOf(&result); err != nil {
			return out, fmt.Errorf("orca send result: %w", err)
		}
		out.MessageID = result.MessageID
		if out.MessageID == "" {
			out.MessageID = result.Message.ID
		}
		if out.MessageID == "" {
			return out, ErrNoMessageID
		}
		out.ChatID = ChatOfHandle(result.Message.ToHandle)
		return out, nil
	}
	out.Code = envelope.ErrorCode()
	out.Message = envelope.ErrorMessage()
	if out.Code == "" && out.Message == "" {
		out.Message = firstLine(stderr)
	}
	return out, nil
}

// sessionHandlePrefix is how Orca addresses one chat (an Orca session) in a
// message's to_handle; a bot chat's id is that session id.
const sessionHandlePrefix = "orca_session_id:"

// ChatOfHandle returns the chat id in an Orca to_handle, or "" when the handle
// does not name a chat.
func ChatOfHandle(handle string) string {
	id, ok := strings.CutPrefix(strings.TrimSpace(handle), sessionHandlePrefix)
	if !ok || !IsUUID(id) {
		return ""
	}
	return strings.ToLower(id)
}

// Envelope is the CLI's standard JSON answer.
type Envelope struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  struct {
		Code    string `json:"code"`
		Message string `json:"message"`
		// Data is where the current CLI puts a bot failure's structured code.
		Data struct {
			BotFailure struct {
				Code string `json:"code"`
			} `json:"botFailure"`
		} `json:"data"`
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

// ToolNameTaken reports whether the CLI refused because the name is in use, by
// the structured code `toolNameTaken` wherever a CLI release put it (top-level
// data, error.data, or the error code itself). A refusal worded only as a
// sentence is not recognised; EnsureTool's paths do not depend on it.
func (e Envelope) ToolNameTaken() bool {
	for _, s := range []string{e.Data.BotFailure.Code, e.Error.Data.BotFailure.Code, e.Error.Code, e.Data.BotFailure.Message, e.Error.Message} {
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
		host, valid := b.host()
		bots = append(bots, Bot{
			ID: b.ID, Name: b.Name, Specialty: b.Specialty, Paused: b.Paused,
			Host: host, invalidServer: !valid,
		})
	}
	return bots, nil
}

type jsonBot struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Specialty   string          `json:"specialty"`
	Paused      bool            `json:"paused"`
	Server      json.RawMessage `json:"server"`
	On          string          `json:"on"`
	Host        string          `json:"host"`
	Environment string          `json:"environment"`
}

func (b jsonBot) host() (string, bool) {
	raw := bytes.TrimSpace(b.Server)
	if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		switch raw[0] {
		case '"':
			var selector string
			if err := json.Unmarshal(raw, &selector); err != nil {
				return "", false
			}
			if strings.TrimSpace(selector) != "" {
				return strings.TrimSpace(selector), true
			}
		case '{':
			// Orca emits { name, on }. It uses the environment ID as on
			// when the display name would be ambiguous.
			var server struct {
				On string `json:"on"`
			}
			if err := json.Unmarshal(raw, &server); err != nil || strings.TrimSpace(server.On) == "" {
				return "", false
			}
			return server.On, true
		default:
			return "", false
		}
	}
	for _, value := range []string{b.On, b.Host, b.Environment} {
		if selector := strings.TrimSpace(value); selector != "" {
			return selector, true
		}
	}
	return "", true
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
