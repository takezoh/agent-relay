package main

// The local end-to-end test: the daemon runs against an in-memory router and a
// scripted Orca CLI (daemon/internal/relay/fake). No network, no Orca process,
// no Cloudflare: `go test ./...` is the daily verification.
//
// Covered here:
//   - hello declares the bots whose Local MCP tool was registered
//   - a notify makes the daemon read the inbox, hand the message to the bot
//     (learning `--on orca.sbx` from the refusal), and acknowledge it
//   - a bot answers through its own Local MCP URL, and the router sees the
//     send as coming from that bot
//   - a refused send stops the pass at that message; the next notify resumes
//   - an unknown outcome (the CLI timed out after Orca took the message) is
//     resent with the same --retry-request id, and Orca replays it: one message
//   - messages stored while the daemon was away are handed over after hello
//   - a bot that left Orca is withdrawn from the declaration

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/host"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/threadchat"
)

const sender = "cf:remote-mcp/muse"

type localDaemon struct {
	router *fake.Router
	orca   *fake.Orca
	mcp    *localmcp.Server
}

func startLocal(t *testing.T, o *fake.Orca, tune func(*orca.OrcaCliAdapter)) *localDaemon {
	t.Helper()
	cli := o.CLI()
	if tune != nil {
		tune(cli)
	}
	return startWith(t, o, localSetup{
		port: cli,
		ensure: func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error {
			return cli.EnsureTool(ctx, bot.Name, urlFor(localmcp.LoopbackHost))
		},
	})
}

// localSetup is how a test daemon reaches Orca: the port (one adapter, or a
// fleet of executors), how it registers the tool, and the thread chats.
type localSetup struct {
	port   device.OrcaPort
	ensure func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error
	chats  *threadchat.Book
}

func startWith(t *testing.T, o *fake.Orca, setup localSetup) *localDaemon {
	t.Helper()
	router := fake.NewRouter()
	tokens, err := localmcp.OpenTokens("")
	if err != nil {
		t.Fatal(err)
	}
	server, err := localmcp.New(localmcp.Options{Addr: "127.0.0.1:0", Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() {
		_ = server.Serve(ctx)
		close(served)
	}()

	registrar := newToolRegistrar(setup.ensure, server.URLFor, tokens, "agent_relay", true, nil)

	orcaDevice, err := device.New(device.Options{
		Resolver:      agents.New(setup.port.BotList, time.Minute),
		Declare:       registrar.Declare,
		Delivery:      device.OrcaDelivery{Orca: setup.port},
		ToolName:      "agent_relay",
		Chats:         setup.chats,
		DeviceName:    "local-test-device",
		Platform:      "test/test",
		DaemonVersion: "test",
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- host.Run(ctx, host.Options{
			URL:         "wss://relay.invalid/device/ws",
			Heartbeat:   time.Hour,
			BaseDelay:   5 * time.Millisecond,
			MaxDelay:    10 * time.Millisecond,
			CallTimeout: 2 * time.Second,
			Transport:   router,
			Device:      orcaDevice,
			OnCaller: func(caller *host.Caller) {
				server.SetCaller(func(ctx context.Context, agentID, op string, args json.RawMessage) (json.RawMessage, error) {
					return caller.Call(ctx, agentID, op, args)
				})
			},
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		<-served
	})
	if !fake.WaitFor(5*time.Second, func() bool { return len(router.Declared()) > 0 }) {
		t.Fatalf("the daemon never declared its bots: hello = %+v", router.Hello())
	}
	return &localDaemon{router: router, orca: o, mcp: server}
}

func TestLocalHandOverCycle(t *testing.T) {
	d := startLocal(t, fake.NewOrca("orca.sbx"), nil)

	hello := d.router.Hello()
	if hello.Protocol != 1 || len(hello.Agents) != 1 || hello.Agents[0].AgentID != fake.DeveloperBotID {
		t.Fatalf("hello = %+v", hello)
	}
	id := d.router.Store(fake.DeveloperBotID, sender, "run the tests")
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Unread(fake.DeveloperBotID)) == 0 }) {
		t.Fatalf("the message was never acknowledged: unread = %+v", d.router.Unread(fake.DeveloperBotID))
	}

	sent := d.orca.Sent()
	if len(sent) != 1 {
		t.Fatalf("orca sends = %+v", sent)
	}
	mail := sent[0]
	if mail.To != "bot:"+fake.DeveloperBotID || mail.On != "orca.sbx" || mail.RetryRequest == "" {
		t.Fatalf("send = %+v", mail)
	}
	for _, want := range []string{"run the tests", "from=" + sender, "message_id=" + id, `reply_to="` + id + `"`} {
		if !strings.Contains(mail.Body, want) {
			t.Fatalf("mail body %q lacks %q", mail.Body, want)
		}
	}
	// The `--on` resolution ran for real: one refusal, then one accepted send.
	if attempts := d.orca.Attempts(); len(attempts) != 2 || attempts[0].On != "" {
		t.Fatalf("attempts = %+v", attempts)
	}
}

func TestABotAnswersThroughItsOwnLocalMCPURL(t *testing.T) {
	d := startLocal(t, fake.NewOrca(""), nil)
	url, ok := d.mcp.URLFor(localmcp.LoopbackHost, fake.DeveloperBotID)
	if !ok || d.orca.ToolURL("Developer", "agent_relay") != url {
		t.Fatalf("the bot must be registered at its own URL: %q vs %q", url, d.orca.ToolURL("Developer", "agent_relay"))
	}

	client := mcp.NewClient(&mcp.Implementation{Name: "bot", Version: "0"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Timeout: 10 * time.Second},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer session.Close()
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"to": sender, "body": "all green", "reply_to": "msg_000000000001"},
	})
	if err != nil || result.IsError {
		t.Fatalf("send_message: %v %+v", err, result)
	}
	sent := d.router.SentMessages()
	if len(sent) != 1 || sent[0].From != fake.DeveloperBotID || sent[0].Args["body"] != "all green" {
		t.Fatalf("router saw %+v", sent)
	}
}

func TestARefusedSendStopsThePassAndTheNextNotifyResumesInOrder(t *testing.T) {
	o := fake.NewOrca("")
	o.RefuseAll = true
	d := startLocal(t, o, nil)

	first := d.router.Store(fake.DeveloperBotID, sender, "first")
	d.router.Store(fake.DeveloperBotID, sender, "second")
	if !fake.WaitFor(5*time.Second, func() bool { return len(o.Attempts()) >= 1 }) {
		t.Fatal("the daemon never tried")
	}
	time.Sleep(50 * time.Millisecond)
	if got := d.router.Position(fake.DeveloperBotID); got != 0 {
		t.Fatalf("a refused message must stay unread: position = %d", got)
	}
	for _, attempt := range o.Attempts() {
		if !strings.Contains(attempt.Body, "first") {
			t.Fatalf("the pass must stop at the first message, not skip it: %q", attempt.Body)
		}
	}

	o.SetRefuseAll(false)
	d.router.Notify(fake.DeveloperBotID)
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Unread(fake.DeveloperBotID)) == 0 }) {
		t.Fatalf("unread = %+v", d.router.Unread(fake.DeveloperBotID))
	}
	sent := o.Sent()
	if len(sent) != 2 || !strings.Contains(sent[0].Body, "message_id="+first) || !strings.Contains(sent[1].Body, "second") {
		t.Fatalf("sends = %+v", sent)
	}
}

func TestAnUnknownOutcomeIsResentAndOrcaReplaysIt(t *testing.T) {
	o := fake.NewOrca("")
	o.TimeoutAfterDelivery = 1 // Orca takes the message, then the CLI times out
	d := startLocal(t, o, func(cli *orca.OrcaCliAdapter) { cli.SendTimeout = 200 * time.Millisecond })

	d.router.Store(fake.DeveloperBotID, sender, "exactly once")
	if !fake.WaitFor(5*time.Second, func() bool { return len(o.Attempts()) == 1 }) {
		t.Fatal("the daemon never tried")
	}
	time.Sleep(400 * time.Millisecond)
	if got := d.router.Position(fake.DeveloperBotID); got != 0 {
		t.Fatalf("an unknown outcome is not acknowledged: position = %d", got)
	}

	d.router.Notify(fake.DeveloperBotID)
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Unread(fake.DeveloperBotID)) == 0 }) {
		t.Fatal("the resend was never acknowledged")
	}
	attempts := o.Attempts()
	if len(o.Sent()) != 1 || o.Replays() != 1 || len(attempts) != 2 || attempts[0].RetryRequest != attempts[1].RetryRequest {
		t.Fatalf("sent=%d replays=%d attempts=%+v", len(o.Sent()), o.Replays(), attempts)
	}
}

func TestMailStoredWhileAwayIsHandedOverAfterHello(t *testing.T) {
	d := startLocal(t, fake.NewOrca(""), nil)
	connects := d.router.Connects()
	d.router.Drop()
	d.router.Store(fake.DeveloperBotID, sender, "while away")
	if !fake.WaitFor(5*time.Second, func() bool { return d.router.Connects() > connects }) {
		t.Fatal("the daemon never reconnected")
	}
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Unread(fake.DeveloperBotID)) == 0 }) {
		t.Fatalf("unread = %+v", d.router.Unread(fake.DeveloperBotID))
	}
	if sent := d.orca.Sent(); len(sent) != 1 || !strings.Contains(sent[0].Body, "while away") {
		t.Fatalf("sends = %+v", sent)
	}
}

func TestABotThatLeftOrcaIsWithdrawn(t *testing.T) {
	o := fake.NewOrca("")
	o.SetBots([]orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}, {ID: qaBotID, Name: "QA"}})
	d := startLocal(t, o, nil)
	if got := len(d.router.Declared()); got != 2 {
		t.Fatalf("declared = %d", got)
	}
	o.SetBots([]orca.Bot{{ID: fake.DeveloperBotID, Name: "Developer"}})
	d.router.RequestRefresh()
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.Declared()) == 1 }) {
		t.Fatalf("declared = %+v", d.router.Declared())
	}
	if d.router.Declared()[0].AgentID != fake.DeveloperBotID {
		t.Fatalf("declared = %+v", d.router.Declared())
	}
}
