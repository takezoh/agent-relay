// Package fake holds the in-memory stand-ins the relay loop is tested against.
//
// Nothing here talks to a network, a process or a disk: the Worker, the Orca
// CLI and the outbox are plain Go values, so the whole delivery → reply cycle
// runs inside `go test` (see cmd/relayd/local_e2e_test.go).
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
	"github.com/takezoh/agent-relay/daemon/internal/wss"
)

// Clock is a settable clock.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock starts at t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

// Now implements relay.Clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// NewState is the in-memory outbox (the same MemoryStore the file store wraps).
func NewState() *dispatch.MemoryStore { return dispatch.NewMemoryStore(100) }

// ---------------------------------------------------------------- transport

// Message is the Worker's view of one request, enough to check the state machine.
type Message struct {
	ID            string
	BotID         string
	Body          string
	State         string
	Acks          []string // "daemon", "orca"
	OrcaMessageID string
	Timeline      []string
}

// Transport is an in-memory Worker: it speaks the protocol/ frames on both
// sides and keeps the request states the real Durable Object would keep.
type Transport struct {
	mu        sync.Mutex
	toDaemon  chan []byte
	conn      *conn
	connected bool
	connects  int

	hello    wire.Hello
	messages map[string]*Message
	order    []string
	inbox    []wire.Reply
	frames   []map[string]any
}

// NewTransport builds a Worker that nobody has connected to yet.
func NewTransport() *Transport {
	return &Transport{
		toDaemon: make(chan []byte, 64),
		messages: map[string]*Message{},
	}
}

// Connect implements relay.TransportPort. Each call is one (re)connection; the
// Worker-side state (messages, inbox) survives it, like the Durable Object does.
func (t *Transport) Connect(ctx context.Context, _ string, _ http.Header) (wss.Conn, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.connected = true
	t.connects++
	t.conn = &conn{t: t, closed: make(chan struct{})}
	return t.conn, nil
}

// Dispatch queues one `dispatch` frame for the daemon, as the Worker does.
func (t *Transport) Dispatch(messageID, botID, body string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.connected {
		return fmt.Errorf("fake transport: no connection")
	}
	msg := t.message(messageID)
	if msg == nil {
		msg = &Message{ID: messageID, State: "queued", Timeline: []string{"queued"}}
		t.messages[messageID] = msg
		t.order = append(t.order, messageID)
	}
	msg.BotID = botID
	msg.Body = body
	msg.State = "dispatching"
	msg.Timeline = append(msg.Timeline, "dispatching")

	frame := map[string]any{
		"type":       wire.TypeDispatch,
		"protocol":   wire.Version,
		"expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		"attempt":    1,
		"message": map[string]any{
			"message_id": messageID,
			"bot_id":     botID,
			"body":       body,
		},
	}
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	select {
	case t.toDaemon <- raw:
		return nil
	default:
		return fmt.Errorf("fake transport: daemon is not reading")
	}
}

// StateOf returns the Worker-side state of one request.
func (t *Transport) StateOf(messageID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if msg := t.message(messageID); msg != nil {
		return msg.State
	}
	return ""
}

// Timeline returns the states one request passed through, in order.
func (t *Transport) Timeline(messageID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if msg := t.message(messageID); msg != nil {
		return append([]string(nil), msg.Timeline...)
	}
	return nil
}

// Acks returns the ack stages the daemon sent for one request.
func (t *Transport) Acks(messageID string) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if msg := t.message(messageID); msg != nil {
		return append([]string(nil), msg.Acks...)
	}
	return nil
}

// OrcaMessageID is what the daemon reported in its orca-stage ack.
func (t *Transport) OrcaMessageID(messageID string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if msg := t.message(messageID); msg != nil {
		return msg.OrcaMessageID
	}
	return ""
}

// Inbox is every reply frame the daemon sent.
func (t *Transport) Inbox() []wire.Reply {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]wire.Reply(nil), t.inbox...)
}

// FramesOfType returns the frames the daemon wrote, filtered by type.
func (t *Transport) FramesOfType(kind string) []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []map[string]any
	for _, frame := range t.frames {
		if frame["type"] == kind {
			out = append(out, frame)
		}
	}
	return out
}

// Hello is the last hello frame.
func (t *Transport) Hello() wire.Hello {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.hello
}

// Connects counts the connections (reconnects included).
func (t *Transport) Connects() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connects
}

func (t *Transport) message(id string) *Message { return t.messages[id] }

// WaitForState blocks until the request reaches state, or the timeout passes.
func (t *Transport) WaitForState(messageID, state string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if t.StateOf(messageID) == state {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

// apply records one frame the daemon wrote and advances the state machine the
// same way the Worker does (dispatch → daemon ack → orca ack → reply).
func (t *Transport) apply(frame map[string]any) {
	t.frames = append(t.frames, frame)
	kind, _ := frame["type"].(string)
	switch kind {
	case wire.TypeHello:
		raw, _ := json.Marshal(frame)
		var hello wire.Hello
		_ = json.Unmarshal(raw, &hello)
		t.hello = hello
	case wire.TypeAck:
		id, _ := frame["message_id"].(string)
		stage, _ := frame["stage"].(string)
		msg := t.message(id)
		if msg == nil {
			return
		}
		msg.Acks = append(msg.Acks, stage)
		if stage == wire.StageOrca {
			msg.OrcaMessageID, _ = frame["orca_message_id"].(string)
			msg.State = "delivered"
			msg.Timeline = append(msg.Timeline, "delivered")
		}
	case wire.TypeNack:
		id, _ := frame["message_id"].(string)
		if msg := t.message(id); msg != nil {
			msg.State = "nacked"
			msg.Timeline = append(msg.Timeline, "nacked")
		}
	case wire.TypeReply:
		raw, _ := json.Marshal(frame)
		var reply wire.Reply
		_ = json.Unmarshal(raw, &reply)
		t.inbox = append(t.inbox, reply)
		if msg := t.message(reply.RequestID); msg != nil {
			msg.State = "reply_received"
			msg.Timeline = append(msg.Timeline, "reply_received")
		}
	}
}

// conn is the daemon's end of the in-memory socket.
type conn struct {
	t      *Transport
	closed chan struct{}
	once   sync.Once
}

func (c *conn) Read(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, fmt.Errorf("fake transport: closed")
	case raw := <-c.t.toDaemon:
		return raw, nil
	}
}

func (c *conn) Write(ctx context.Context, data []byte) error {
	select {
	case <-c.closed:
		return fmt.Errorf("fake transport: closed")
	default:
	}
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		return fmt.Errorf("fake transport: frame is not JSON: %w", err)
	}
	c.t.mu.Lock()
	defer c.t.mu.Unlock()
	c.t.apply(frame)
	return nil
}

func (c *conn) Ping(context.Context) error { return nil }

func (c *conn) Close(websocket.StatusCode, string) error {
	c.once.Do(func() {
		close(c.closed)
		c.t.mu.Lock()
		c.t.connected = false
		c.t.mu.Unlock()
	})
	return nil
}

// ---------------------------------------------------------------- orca

// SendAttempt is one `orca orchestration send` the daemon asked for.
type SendAttempt struct {
	Args    []string
	Subject string
	Body    string
	On      string
	To      string
	From    string
	// Env is the child environment the adapter handed the fake. It is how the
	// tests check that the daemon's own agent-session variables were dropped.
	Env []string
}

// Orca is a scripted Orca CLI. It is a Runner (and an orca.EnvRunner), so the
// real adapter (including the environment sanitising, the `--on` resolution and
// the one-time retries) is what runs in the tests.
type Orca struct {
	mu sync.Mutex
	// Bots is `bot list --json`. When empty, a single Developer bot is used.
	Bots []orca.Bot
	// Server is the Orca server the bot lives on ("orca.sbx"); "" means "this
	// computer", where no --on is needed.
	Server string
	// BotListServer makes `bot list --json` publish that server per bot. The
	// real CLI does not (measured), which is why the adapter usually learns the
	// server from the send error; set it to exercise the other path.
	BotListServer bool
	// RefuseAll makes every send fail without naming a server (a bot that is
	// gone): the injection that proves the harness detects a failed delivery.
	RefuseAll bool
	// ReplyBody is what the bot answers with (queued after a successful send).
	ReplyBody string
	// NoReply keeps the fake from queueing that answer: the bot then answers
	// only through the Local MCP tool (or not at all).
	NoReply bool

	// Failure modes measured on the real CLI (design 2.4). Each one is a way the
	// adapter has to recover without an infinite retry.
	//
	// FenceOnOrcaEnv refuses with consumer_fenced while any ORCA_* variable is
	// in the child environment: the adapter's second attempt (every ORCA_*
	// removed) is the one that gets through.
	FenceOnOrcaEnv bool
	// FenceAlways refuses every send with consumer_fenced, even after the
	// environment was cleared: the adapter must report it, not loop.
	FenceAlways bool
	// RequireFrom refuses without `--from` (no_active_sender_terminal).
	RequireFrom bool
	// BlockSend waits for the CLI deadline instead of answering: the adapter
	// must give up (the outcome is unknown, it is not retried).
	BlockSend bool
	// TerminalOnlyMailbox makes `orchestration check` print the terminal-only
	// warning before its JSON.
	TerminalOnlyMailbox bool
	// RefuseTools makes `bot tools add` fail.
	RefuseTools bool

	attempts []SendAttempt
	sent     []SendAttempt
	mail     []orca.Mail
	nextID   int
	tools    map[string]string // bot/name -> URL
	toolAdds int
	// toolRemoves counts successful `bot tools rm` calls.
	toolRemoves int
}

// NewOrca builds an Orca whose only bot lives on server ("" = local).
func NewOrca(server string) *Orca {
	return &Orca{
		Server:    server,
		ReplyBody: "done: reply from the fake bot",
		tools:     map[string]string{},
	}
}

// OrcaCliAdapter is the real adapter (OrcaCliAdapter) wired to this fake
// process spawn.
func (o *Orca) CLI() *orca.OrcaCliAdapter {
	cli := orca.New("orca-fake")
	cli.Runner = o
	cli.Timeout = 5 * time.Second
	cli.SendTimeout = 5 * time.Second
	cli.VersionTimeout = time.Second
	cli.CheckPeriod = time.Second
	cli.Log = func(string, ...any) {}
	return cli
}

// Attempts is every send the daemon tried, in order.
func (o *Orca) Attempts() []SendAttempt {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]SendAttempt(nil), o.attempts...)
}

// Sent is the attempts the CLI accepted.
func (o *Orca) Sent() []SendAttempt {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]SendAttempt(nil), o.sent...)
}

// QueueReply makes the bot answer requestID with body on the next Check.
func (o *Orca) QueueReply(requestID, body string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.mail = append(o.mail, mailFor(requestID, body, len(o.mail)+1))
}

// Run implements orca.Runner. It has no environment to show, so it runs as if
// the adapter passed none.
func (o *Orca) Run(ctx context.Context, _ string, args []string, stdin []byte) (orca.Result, error) {
	return o.handle(ctx, args, stdin, nil)
}

// RunEnv implements orca.EnvRunner: the fake sees the environment the adapter
// gives the child, which is what lets it reproduce `consumer_fenced` and check
// that the retry really dropped the variables.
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
	case len(args) >= 2 && args[0] == "orchestration" && args[1] == "check":
		return o.check(), nil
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
	attempt := SendAttempt{Body: stdin, Env: append([]string(nil), env...)}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--to":
			if i+1 < len(args) {
				attempt.To = args[i+1]
			}
		case "--on":
			if i+1 < len(args) {
				attempt.On = args[i+1]
			}
		case "--from":
			if i+1 < len(args) {
				attempt.From = args[i+1]
			}
		case "--subject":
			if i+1 < len(args) {
				attempt.Subject = args[i+1]
			}
		}
	}
	o.mu.Lock()
	o.attempts = append(o.attempts, attempt)
	server := o.Server
	refuse := o.RefuseAll
	fenceOnEnv := o.FenceOnOrcaEnv
	fenceAlways := o.FenceAlways
	requireFrom := o.RequireFrom
	block := o.BlockSend
	o.mu.Unlock()

	if block {
		// A CLI that never answers: the adapter's own deadline must end it.
		<-ctx.Done()
		return orca.Result{}, ctx.Err()
	}
	if fenceAlways {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("consumer_fenced", "consumer fenced: --from belongs to another agent session")}, nil
	}
	if fenceOnEnv && hasOrcaEnv(env) {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("consumer_fenced", "consumer fenced: --from belongs to another agent session")}, nil
	}
	if requireFrom && attempt.From == "" {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("no_active_sender_terminal", "no active sender terminal: pass --from <handle>")}, nil
	}
	if refuse {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", "there is no bot with that id on this computer")}, nil
	}

	// The CLI cannot route a bot id to another server: it refuses and names the
	// server, which is what the adapter's one-time retry learns from.
	if server != "" && attempt.On != server {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", fmt.Sprintf(
			"There is no bot named %s on this computer. Developer is on %s: use --on %s --to bot:Developer.",
			strings.TrimPrefix(attempt.To, "bot:"), server, server))}, nil
	}

	o.mu.Lock()
	o.sent = append(o.sent, attempt)
	o.nextID++
	messageID := fmt.Sprintf("orca_msg_%04d", o.nextID)
	if !o.NoReply {
		o.mail = append(o.mail, mailFor(messageID, o.ReplyBody, o.nextID))
	}
	o.mu.Unlock()
	return okJSON(map[string]any{"messageId": messageID}), nil
}

// hasOrcaEnv reports whether any ORCA_* variable reached the child.
func hasOrcaEnv(env []string) bool {
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(name), "ORCA_") {
			return true
		}
	}
	return false
}

// check answers `orchestration check --peek --json`, with the terminal-only
// warning in front of the JSON when that mode is on.
func (o *Orca) check() orca.Result {
	res := okJSON(map[string]any{"messages": o.takeMail()})
	o.mu.Lock()
	terminalOnly := o.TerminalOnlyMailbox
	o.mu.Unlock()
	if terminalOnly {
		warning := "warning: terminal-only mailbox: a closed terminal loses answers\n"
		res.Stdout = append([]byte(warning), res.Stdout...)
	}
	return res
}

// toolsAdd answers `bot tools add <url> --name <name> --bot <bot> --json`. A
// second registration of the same name is `toolNameTaken`, like the real CLI.
func (o *Orca) toolsAdd(args []string) orca.Result {
	var url, name, bot string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--name":
			if i+1 < len(args) {
				name = args[i+1]
			}
		case "--bot":
			if i+1 < len(args) {
				bot = args[i+1]
			}
		}
	}
	if url == "" && len(args) > 3 {
		url = args[3]
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.RefuseTools {
		return orca.Result{ExitCode: 1, Stdout: errorJSON("runtime_error", "Can't reach this app.")}
	}
	o.toolAdds++
	key := bot + "/" + name
	if _, taken := o.tools[key]; taken {
		return orca.Result{ExitCode: 1, Stdout: []byte(`{"ok":false,"error":{"code":"runtime_error","message":"toolNameTaken"},"data":{"botFailure":{"code":"toolNameTaken"}}}`)}
	}
	o.tools[key] = url
	return okJSON(map[string]any{"tool": map[string]any{"name": name, "url": url, "bot": bot, "remote": true}})
}

// toolsList answers `bot tools --bot <bot> --json` with the bot's own tools.
func (o *Orca) toolsList(bot string) orca.Result {
	o.mu.Lock()
	defer o.mu.Unlock()
	own := []map[string]any{}
	for key, url := range o.tools {
		b, name, ok := strings.Cut(key, "/")
		if ok && b == bot {
			own = append(own, map[string]any{"name": name, "url": url})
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
	for i := 0; i < len(args); i++ {
		if args[i] == "--bot" && i+1 < len(args) {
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

// PendingMail is how many mails the fake mailbox still holds (a poll consumes
// them, like `--peek` answers one batch).
func (o *Orca) PendingMail() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.mail)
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

func (o *Orca) takeMail() []map[string]any {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make([]map[string]any, 0, len(o.mail))
	for _, mail := range o.mail {
		out = append(out, map[string]any{
			"id":          mail.ID,
			"body":        mail.Body,
			"from_handle": mail.FromHandle,
			"payload":     fmt.Sprintf(`{"requestId":%q}`, mail.RequestID),
		})
	}
	o.mail = nil
	return out
}

func mailFor(requestID, body string, n int) orca.Mail {
	return orca.Mail{
		ID:         fmt.Sprintf("orca_reply_%04d", n),
		Body:       body,
		FromHandle: "orca_session_id:fake",
		RequestID:  requestID,
	}
}

// DeveloperBotID is the bot the fakes offer by default.
const DeveloperBotID = "c915bfa1-c423-4deb-96f3-3552d45f0222"

func okJSON(result map[string]any) orca.Result {
	raw, _ := json.Marshal(map[string]any{"ok": true, "result": result})
	return orca.Result{Stdout: raw}
}

func errorJSON(code, message string) []byte {
	raw, _ := json.Marshal(map[string]any{"ok": false, "error": map[string]any{"code": code, "message": message}})
	return raw
}
