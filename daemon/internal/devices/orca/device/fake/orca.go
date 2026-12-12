package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// DeveloperBotID is the bot the fakes offer by default.
const DeveloperBotID = "c915bfa1-c423-4deb-96f3-3552d45f0222"

// SendAttempt is one `orca orchestration send` the daemon asked for.
type SendAttempt struct {
	Args         []string
	Subject      string
	Body         string
	On           string
	To           string
	From         string
	RetryRequest string
	// Chat is the --chat value ("new" or a chat id), Full whether --full was
	// passed, and LandedIn the chat a delivered send went to.
	Chat     string
	Full     bool
	LandedIn string
	// Env is the child environment the adapter handed the fake.
	Env []string
}

// Orca is a scripted Orca CLI. It is a Runner (and an orca.EnvRunner), so the
// real adapter (environment sanitising, `--on` resolution, the request id, the
// one-time retries) is what runs in the tests.
//
// It keeps Orca's request receipts: a send with a `--retry-request` id that
// already delivered replays the recorded messageId and delivers nothing new,
// and a send that failed records nothing (Orca 1.4.300 behaviour, checked on a
// real host: two sends with one id returned the same messageId).
type Orca struct {
	mu sync.Mutex
	// Bots is `bot list --json`. When empty, a single Developer bot is used.
	Bots []orca.Bot
	// Server is the Orca server the bot lives on ("orca.sbx"); "" is this computer.
	Server string
	// BotListServer makes `bot list --json` publish that server per bot.
	BotListServer bool
	// RefuseAll refuses every send without naming a server.
	RefuseAll bool
	// FenceOnOrcaEnv refuses with consumer_fenced while any ORCA_* variable is set.
	FenceOnOrcaEnv bool
	// FenceAlways refuses every send with consumer_fenced.
	FenceAlways bool
	// RequireFrom refuses without `--from` (no_active_sender_terminal).
	RequireFrom bool
	// BlockSend waits for the CLI deadline instead of answering.
	BlockSend bool
	// TimeoutAfterDelivery is how many of the next sends deliver and record
	// their receipt, then hang until the CLI deadline: an unknown outcome that
	// in fact reached the bot.
	TimeoutAfterDelivery int
	// RefuseTools makes `bot tools add` fail.
	RefuseTools bool
	// ProbeTools makes `bot tools add <url>` check the URL first, like orcad's
	// sign-in probe: http only to localhost/127.0.0.1/[::1], then a POST of an
	// MCP initialize that must be answered 2xx with a result. A refusal is
	// "This app isn't supported yet." (401, or a host it does not allow) or
	// "Can't reach this app." (anything else), as orcad words them.
	ProbeTools bool
	// TakenAsSentence words a taken name as the Windows host's Orca did: only
	// "This bot already has a tool named <name>.", with no structured code.
	TakenAsSentence bool
	// ToolCheckStuck makes `bot tools --bot <name> --json` fail the way Orca does
	// when its live Claude Code tool check does not stop in time; add and rm
	// still work, as they run no check.
	ToolCheckStuck bool

	attempts    []SendAttempt
	sent        []SendAttempt
	replays     int
	receipts    map[string]receipt // retry-request id -> what it delivered
	chats       map[string]string  // chat id -> bot id (chats that exist)
	nextChat    int
	nextID      int
	tools       map[string]string // bot/name -> URL
	toolAdds    int
	toolRemoves int
}

// NewOrca builds an Orca whose bot lives on server ("" = local).
func NewOrca(server string) *Orca {
	return &Orca{Server: server, receipts: map[string]receipt{}, chats: map[string]string{}, tools: map[string]string{}}
}

// receipt is what a delivered send left behind for a replay.
type receipt struct {
	messageID, chat string
}

// CloseChat deletes a chat, as closing or deleting it in Orca does: a later
// `--chat <id>` is refused with bot_chat_not_found.
func (o *Orca) CloseChat(chatID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	delete(o.chats, chatID)
}

// ChatCount is how many chats the relay's sends have started.
func (o *Orca) ChatCount() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.nextChat
}

// CLI is the real adapter wired to this fake process spawn.
func (o *Orca) CLI() *orca.OrcaCliAdapter {
	cli := orca.New("orca-fake")
	cli.Runner = o
	cli.Timeout = 5 * time.Second
	cli.SendTimeout = 5 * time.Second
	cli.VersionTimeout = time.Second
	cli.Log = func(string, ...any) {}
	return cli
}

// Attempts is every send the daemon tried, in order.
func (o *Orca) Attempts() []SendAttempt {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]SendAttempt(nil), o.attempts...)
}

// Sent is the sends that delivered a new message to a bot.
func (o *Orca) Sent() []SendAttempt {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]SendAttempt(nil), o.sent...)
}

// Replays counts sends answered from a receipt (nothing new delivered).
func (o *Orca) Replays() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.replays
}

// SetRefuseAll switches RefuseAll under the lock (tests flip it mid-run).
func (o *Orca) SetRefuseAll(refuse bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.RefuseAll = refuse
}

// SetBots replaces the bot list under the lock.
func (o *Orca) SetBots(bots []orca.Bot) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.Bots = bots
}

// Run implements orca.Runner.
func (o *Orca) Run(ctx context.Context, _ string, args []string, stdin []byte) (orca.Result, error) {
	return o.handle(ctx, args, stdin, nil)
}

// RunEnv implements orca.EnvRunner.
func (o *Orca) RunEnv(ctx context.Context, _ string, args []string, stdin []byte, env []string) (orca.Result, error) {
	return o.handle(ctx, args, stdin, env)
}

func (o *Orca) handle(ctx context.Context, args []string, stdin []byte, env []string) (orca.Result, error) {
	switch {
	case len(args) == 1 && args[0] == "--version":
		return okJSON(map[string]any{"version": "orca fake"}), nil
	case len(args) >= 2 && args[0] == "bot" && args[1] == "list":
		return okJSON(map[string]any{"bots": o.botList(), "clients": []any{}, "unreachable": []any{}}), nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "tools" && args[2] == "add":
		return o.toolsAdd(args), nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "tools" && args[2] == "rm":
		return o.toolsRm(args), nil
	case len(args) >= 3 && args[0] == "bot" && args[1] == "tools" && args[2] == "--bot":
		return o.toolsList(args[3]), nil
	case len(args) >= 2 && args[0] == "orchestration" && args[1] == "send":
		return o.send(ctx, args, string(stdin), env)
	}
	return orca.Result{ExitCode: 2, Stderr: []byte("unexpected command: " + strings.Join(args, " "))}, nil
}

func (o *Orca) botList() []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	bots := o.Bots
	if len(bots) == 0 {
		bots = []orca.Bot{{ID: DeveloperBotID, Name: "Developer", Specialty: "coding"}}
	}
	out := make([]map[string]any, 0, len(bots))
	for _, bot := range bots {
		entry := map[string]any{"id": bot.ID, "name": bot.Name, "specialty": bot.Specialty, "paused": bot.Paused}
		if o.BotListServer && o.Server != "" {
			entry["server"] = o.Server
		}
		out = append(out, entry)
	}
	return out
}

func (o *Orca) send(ctx context.Context, args []string, stdin string, env []string) (orca.Result, error) {
	attempt := SendAttempt{Args: append([]string(nil), args...), Body: stdin, Env: append([]string(nil), env...)}
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--to":
			attempt.To = args[i+1]
		case "--on":
			attempt.On = args[i+1]
		case "--from":
			attempt.From = args[i+1]
		case "--subject":
			attempt.Subject = args[i+1]
		case "--retry-request":
			attempt.RetryRequest = args[i+1]
		case "--chat":
			attempt.Chat = args[i+1]
		}
	}
	for _, a := range args {
		if a == "--full" {
			attempt.Full = true
		}
	}
	o.mu.Lock()
	o.attempts = append(o.attempts, attempt)
	if r, ok := o.receipts[attempt.RetryRequest]; ok && attempt.RetryRequest != "" {
		o.replays++
		o.mu.Unlock()
		return sendAnswer(attempt.Full, r), nil
	}
	if attempt.Chat != "" && attempt.Chat != "new" {
		if bot, ok := o.chats[attempt.Chat]; !ok || "bot:"+bot != attempt.To {
			o.mu.Unlock()
			// orcad 1.4.286 (IHa): a chat the bot does not have.
			return orca.Result{ExitCode: 1, Stdout: errorJSON(orca.ChatGoneCode, "Developer has no chat "+attempt.Chat+", so pick one that `orca bot chats --bot \"Developer\"` lists.")}, nil
		}
	}
	server, refuse := o.Server, o.RefuseAll
	fenceOnEnv, fenceAlways, requireFrom, block := o.FenceOnOrcaEnv, o.FenceAlways, o.RequireFrom, o.BlockSend
	o.mu.Unlock()

	if block {
		<-ctx.Done()
		return orca.Result{}, ctx.Err()
	}
	if fenceAlways || (fenceOnEnv && hasOrcaEnv(env)) {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("consumer_fenced", "consumer fenced: --from belongs to another agent session")}, nil
	}
	if requireFrom && attempt.From == "" {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("no_active_sender_terminal", "no active sender terminal: pass --from <handle>")}, nil
	}
	if refuse {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", "there is no bot with that id on this computer")}, nil
	}
	if server != "" && attempt.On != server {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", fmt.Sprintf(
			"There is no bot named %s on this computer. Developer is on %s: use --on %s --to bot:Developer.",
			strings.TrimPrefix(attempt.To, "bot:"), server, server))}, nil
	}

	o.mu.Lock()
	o.nextID++
	messageID := fmt.Sprintf("orca_msg_%04d", o.nextID)
	landed := attempt.Chat
	if landed == "new" {
		o.nextChat++
		landed = fmt.Sprintf("00000000-0000-4000-8000-%012d", o.nextChat)
		o.chats[landed] = strings.TrimPrefix(attempt.To, "bot:")
	}
	attempt.LandedIn = landed
	o.sent = append(o.sent, attempt)
	r := receipt{messageID: messageID, chat: landed}
	if attempt.RetryRequest != "" {
		o.receipts[attempt.RetryRequest] = r
	}
	hang := o.TimeoutAfterDelivery > 0
	if hang {
		o.TimeoutAfterDelivery--
	}
	o.mu.Unlock()
	if hang {
		<-ctx.Done()
		return orca.Result{}, ctx.Err()
	}
	return sendAnswer(attempt.Full, r), nil
}

// sendAnswer is the CLI's answer to a delivered send: the concise view, or with
// --full the record, whose message.to_handle names the chat (orcad 1.4.286).
func sendAnswer(full bool, r receipt) orca.Result {
	if !full {
		return okJSON(map[string]any{"messageId": r.messageID})
	}
	message := map[string]any{"id": r.messageID, "type": "question"}
	if r.chat != "" {
		message["to_handle"] = "orca_session_id:" + r.chat
	}
	return okJSON(map[string]any{"message": message, "next": "the bot answers"})
}

// SbxVM is the `sbx exec -i <VM> <orca>` hop in front of a fake Orca: it
// checks the hop's argv and hands the inner Orca command to the fake, so an
// executor built with orca.HopRunner and orca.SbxHop runs against it.
type SbxVM struct {
	Name    string
	OrcaBin string
	Orca    *Orca

	mu     sync.Mutex
	hopped int
}

// Run implements orca.Runner.
func (v *SbxVM) Run(ctx context.Context, bin string, args []string, stdin []byte) (orca.Result, error) {
	return v.RunEnv(ctx, bin, args, stdin, nil)
}

// RunEnv implements orca.EnvRunner.
func (v *SbxVM) RunEnv(ctx context.Context, bin string, args []string, stdin []byte, env []string) (orca.Result, error) {
	prefix := []string{"exec", "-i", v.Name, v.OrcaBin}
	if bin != "sbx" || len(args) < len(prefix) || strings.Join(args[:len(prefix)], "\x00") != strings.Join(prefix, "\x00") {
		return orca.Result{ExitCode: 2, Stderr: []byte("not an sbx hop into " + v.Name + ": " + bin + " " + strings.Join(args, " "))}, nil
	}
	v.mu.Lock()
	v.hopped++
	v.mu.Unlock()
	return v.Orca.RunEnv(ctx, v.OrcaBin, args[len(prefix):], stdin, env)
}

// Hopped is how many commands went through the hop.
func (v *SbxVM) Hopped() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.hopped
}

func hasOrcaEnv(env []string) bool {
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(name), "ORCA_") {
			return true
		}
	}
	return false
}

// toolsAdd answers `bot tools add <url> --name <name> --bot <bot> --json`. A
// second registration of the same name is `toolNameTaken`, like the real CLI.
func (o *Orca) toolsAdd(args []string) orca.Result {
	var url, name, bot string
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "--name":
			name = args[i+1]
		case "--bot":
			bot = args[i+1]
		}
	}
	if len(args) > 3 {
		url = args[3]
	}
	o.mu.Lock()
	probe := o.ProbeTools
	o.mu.Unlock()
	if probe && isURLSource(url) { // orcad probes URL sources only, not commands
		if refusal := probeTool(url); refusal != "" {
			return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", refusal)}
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.RefuseTools {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", "Can't reach this app.")}
	}
	o.toolAdds++
	key := bot + "/" + name
	if _, taken := o.tools[key]; taken {
		if o.TakenAsSentence {
			return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", "This bot already has a tool named "+name+".")}
		}
		return orca.Result{ExitCode: 1, Stdout: []byte(`{"ok":false,"error":{"code":"runtime_error","message":"toolNameTaken"},"data":{"botFailure":{"code":"toolNameTaken"}}}`)}
	}
	o.tools[key] = url
	return okJSON(map[string]any{"tool": map[string]any{"name": name, "url": url, "bot": bot, "remote": true}})
}

// toolsList answers `bot tools --bot <bot> --json` with the bot's own tools.
func (o *Orca) toolsList(bot string) orca.Result {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.ToolCheckStuck {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", "Claude Code tool check is still closing. Try again once it stops.")}
	}
	own := []map[string]any{}
	for key, source := range o.tools {
		b, name, ok := strings.Cut(key, "/")
		if ok && b == bot {
			// orcad shows `detail`: the URL, or the command and its arguments
			// without the leading KEY=VALUE words, which become the tool's env.
			own = append(own, map[string]any{"name": name, "detail": orca.ShownSource(source)})
		}
	}
	return okJSON(map[string]any{"own": own, "inherited": []any{}})
}

// toolsRm answers `bot tools rm <name> --bot <bot> --json`.
func (o *Orca) toolsRm(args []string) orca.Result {
	var name, bot string
	if len(args) >= 4 {
		name = args[3]
	}
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--bot" {
			bot = args[i+1]
		}
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	key := bot + "/" + name
	if _, ok := o.tools[key]; !ok {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("not_found", "no such tool "+name)}
	}
	delete(o.tools, key)
	o.toolRemoves++
	return okJSON(map[string]any{"removed": name})
}

// ToolAdds counts `bot tools add` invocations (refused ones included).
func (o *Orca) ToolAdds() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.toolAdds
}

// ToolRegistered reports whether the fake holds a registration for bot/name.
func (o *Orca) ToolRegistered(bot, name string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.tools[bot+"/"+name]
	return ok
}

// ToolURL is the URL the fake holds for bot/name ("" when there is none).
func (o *Orca) ToolURL(bot, name string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.tools[bot+"/"+name]
}

// ToolRemoves counts successful `bot tools rm` calls.
func (o *Orca) ToolRemoves() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.toolRemoves
}

// EnvOf returns the environment the last send attempt was given.
func (o *Orca) EnvOf() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.attempts) == 0 {
		return nil
	}
	return append([]string(nil), o.attempts[len(o.attempts)-1].Env...)
}

func okJSON(result map[string]any) orca.Result {
	raw, _ := json.Marshal(map[string]any{"ok": true, "result": result})
	return orca.Result{Stdout: raw}
}

func errorJSON(code, message string) []byte {
	raw, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": message}})
	return raw
}

// probeTool is the fake of orcad's probe before `bot tools add` saves a URL
// tool (hJe / Zzh in orcad 0.1.0+ccfb97c13fb4). It returns "" when the tool
// would be accepted without a sign-in, or orcad's refusal text.
func probeTool(raw string) string {
	const unsupported = "This app isn\u2019t supported yet."
	const unavailable = "Can\u2019t reach this app. Check the address, then try again."
	u, err := url.Parse(raw)
	if err != nil {
		return unavailable
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1"
	if !(u.Scheme == "https" || u.Scheme == "http" && local) {
		return unsupported
	}
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"Orca","version":"1"}}}`
	req, err := http.NewRequest(http.MethodPost, raw, strings.NewReader(body))
	if err != nil {
		return unavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return unavailable
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		// orcad then looks for OAuth metadata; the Local MCP has none.
		return unsupported
	case resp.StatusCode >= 200 && resp.StatusCode < 300 && strings.Contains(string(answer), `"result"`):
		return ""
	default:
		return unavailable
	}
}

// SetTool puts a registration in place, as an earlier relayd run would have.
func (o *Orca) SetTool(bot, name, url string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.tools[bot+"/"+name] = url
}

// urlSource is how orcad (BYs) tells a URL source from a command: a scheme at
// the start of the source.
var urlSource = regexp.MustCompile(`(?i)^(https?:|[a-z][a-z0-9+.-]*://)`)

func isURLSource(source string) bool { return urlSource.MatchString(strings.TrimSpace(source)) }
