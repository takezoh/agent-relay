package main

// The local end-to-end test: the daemon runs against an in-memory router and a
// scripted Orca CLI (daemon/internal/relay/fake). No network, no Orca process,
// no Cloudflare: `go test ./...` is the daily verification.
//
// Covered here:
//   - hello declares the bots whose Local MCP tool was registered
//   - a notify makes the daemon read the inbox and send the bot one
//     notification per message (learning `--on orca.sbx` from the refusal)
//   - the notification is the message id and the delivery notice; the device
//     never acknowledges, so the bot's read position stays where it is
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
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/host"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/protocol"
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
// fleet of executors) and how it registers the tool.
type localSetup struct {
	port   device.OrcaPort
	ensure func(ctx context.Context, bot orca.Bot, urlFor func(string) string) error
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
	items, _ := setup.port.(device.ItemsPort)

	orcaDevice, err := device.New(device.Options{
		Resolver:      agents.New(setup.port.BotList, time.Minute),
		Declare:       registrar.Declare,
		Delivery:      device.OrcaDelivery{Orca: setup.port},
		Items:         items,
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
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.orca.Sent()) == 1 }) {
		t.Fatalf("the message was never handed over: unread = %+v", d.router.Unread(fake.DeveloperBotID))
	}

	sent := d.orca.Sent()
	mail := sent[0]
	if mail.To != "bot:"+fake.DeveloperBotID || mail.On != "orca.sbx" || mail.RetryRequest == "" {
		t.Fatalf("send = %+v", mail)
	}
	if mail.Subject != "Agent Relay message" || mail.Body != id+"\n"+protocol.Notice() {
		t.Fatalf("send = %+v", mail)
	}
	// The device delivered a notification and said so; it did not read it.
	if !d.router.Notified(id) {
		t.Fatal("the message is still unnotified after the send")
	}
	if got := d.router.Position(fake.DeveloperBotID); got != 0 {
		t.Fatalf("the device advanced the bot's read position: %d", got)
	}
	// The unread window never shrinks, so a second notify must not send again.
	d.router.Notify(fake.DeveloperBotID)
	time.Sleep(100 * time.Millisecond)
	if got := len(d.orca.Sent()); got != 1 {
		t.Fatalf("the same message was handed over twice: %d sends", got)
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
	second := d.router.Store(fake.DeveloperBotID, sender, "second")
	if !fake.WaitFor(5*time.Second, func() bool { return len(o.Attempts()) >= 1 }) {
		t.Fatal("the daemon never tried")
	}
	time.Sleep(50 * time.Millisecond)
	if got := d.router.Position(fake.DeveloperBotID); got != 0 {
		t.Fatalf("the device must not advance the read position: %d", got)
	}
	if d.router.Notified(first) {
		t.Fatal("a refused send must leave the message unnotified")
	}
	for _, attempt := range o.Attempts() {
		if !strings.Contains(attempt.Body, first) {
			t.Fatalf("the pass must stop at the first message, not skip it: %q", attempt.Body)
		}
	}

	o.SetRefuseAll(false)
	d.router.Notify(fake.DeveloperBotID)
	if !fake.WaitFor(5*time.Second, func() bool { return len(o.Sent()) == 2 }) {
		t.Fatalf("sends = %+v", o.Sent())
	}
	sent := o.Sent()
	if !strings.Contains(sent[0].Body, first) || !strings.Contains(sent[1].Body, second) {
		t.Fatalf("sends = %+v", sent)
	}
	if !d.router.Notified(first) || !d.router.Notified(second) {
		t.Fatal("both messages must be notified after the resumed pass")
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
		t.Fatalf("the device must not advance the read position: %d", got)
	}

	d.router.Notify(fake.DeveloperBotID)
	if !fake.WaitFor(5*time.Second, func() bool { return o.Replays() == 1 }) {
		t.Fatal("the resend never reached Orca")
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
	id := d.router.Store(fake.DeveloperBotID, sender, "while away")
	if !fake.WaitFor(5*time.Second, func() bool { return d.router.Connects() > connects }) {
		t.Fatal("the daemon never reconnected")
	}
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.orca.Sent()) == 1 }) {
		t.Fatalf("unread = %+v", d.router.Unread(fake.DeveloperBotID))
	}
	if sent := d.orca.Sent(); !strings.Contains(sent[0].Body, id) {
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

// The Orca device declares list_items in hello, and a list_items tool_call
// returns the bot's item in the projected shape.
func TestToolCallsReadOrcaItems(t *testing.T) {
	o := fake.NewOrca("")
	var fixture orca.Item
	if err := json.Unmarshal([]byte(`{
	  "number":12,"uid":"u1","title":"Rotate the staging certificate","status":"needs_you","description":"long markdown","doneMeans":"Staging serves the new certificate.",
	  "assignee":{"kind":"bot","botId":"00000000-0000-4000-8000-000000000001","name":"Example Bot"},
	  "owner":{"botId":"00000000-0000-4000-8000-000000000001","name":"Example Bot"},
	  "wait":null,
	  "question":{"eventId":"e100","gist":"The fix passed review.","text":"The fix passed review. ...","decisions":[{"question":"Merge and deploy now?","replies":[{"label":"Merge and deploy","recommended":true},{"label":"Merge only","recommended":false}]}]},
	  "links":[
	   {"kind":"dispatch","ref":"ctx_0000000000a1","latest":"ctx_0000000000a2","title":"Fix","state":"completed","startedAt":1798111861000,"settledAt":1798114424836,"pr":{"url":"https://example.invalid/example/repo/pull/1","state":"open","number":1}},
	   {"kind":"pr","ref":"example/repo#2","pr":{"url":"https://example.invalid/example/repo/pull/2","state":"merged","number":2}},
	   {"kind":"automation","ref":"a1","name":"Check","active":true}],
	  "version":3,"lastEventId":"e101","createdAt":1798000000000,"updatedAt":1798100000000,"closedAt":null
	}`), &fixture); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	o.SetItems("Developer", []orca.Item{fixture})
	d := startLocal(t, o, nil)
	hello := d.router.Hello()
	names := make([]string, 0, len(hello.Tools))
	for _, raw := range hello.Tools {
		var def struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(raw, &def); err != nil {
			t.Fatalf("hello.tools entry: %v", err)
		}
		names = append(names, def.Name)
	}
	if strings.Join(names, ",") != "list_items" {
		t.Fatalf("hello tools = %v", names)
	}

	d.router.ToolCall("tc_list_items", "list_items", "ws:test/"+fake.DeveloperBotID,
		map[string]any{"bots": []string{fake.DeveloperBotID}}, 5000)
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.ToolResults()) == 1 }) {
		t.Fatal("the device did not answer the list_items tool_call")
	}
	result := d.router.ToolResults()[0]
	if result.Type != contract.TypeToolResult || result.CallID != "tc_list_items" || !result.OK || result.Error != nil {
		t.Fatalf("tool_result = %+v", result)
	}
	var callResult struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StructuredContent struct {
			ReadAt string `json:"read_at"`
			Bots   []struct {
				Bot       string           `json:"bot"`
				Name      string           `json:"name"`
				OK        bool             `json:"ok"`
				Truncated bool             `json:"truncated"`
				Items     []map[string]any `json:"items"`
			} `json:"bots"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(result.Result, &callResult); err != nil {
		t.Fatalf("CallToolResult: %v (%s)", err, result.Result)
	}
	if callResult.Content[0].Text != "list_items: 1 bot(s) read, 0 failed" {
		t.Fatalf("content = %+v", callResult.Content)
	}
	if callResult.StructuredContent.ReadAt == "" || len(callResult.StructuredContent.Bots) != 1 {
		t.Fatalf("structuredContent = %+v", callResult.StructuredContent)
	}
	bot := callResult.StructuredContent.Bots[0]
	if bot.Bot != fake.DeveloperBotID || bot.Name != "Developer" || !bot.OK || bot.Truncated || len(bot.Items) != 1 {
		t.Fatalf("bot = %+v", bot)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(`{
	  "number":12,"title":"Rotate the staging certificate","status":"needs_you",
	  "assignee":{"kind":"bot","name":"Example Bot"},
	  "done_means":"Staging serves the new certificate.",
	  "wait":null,
	  "question":{"event_id":"e100","gist":"The fix passed review.","text":"The fix passed review. ...","decisions":[{"question":"Merge and deploy now?","replies":[{"label":"Merge and deploy","recommended":true},{"label":"Merge only","recommended":false}]}]},
	  "workers":[{"dispatch":"ctx_0000000000a2","title":"Fix","state":"completed","started_at":"2026-12-24T11:31:01.000Z","settled_at":"2026-12-24T12:13:44.836Z"}],
	  "prs":["https://example.invalid/example/repo/pull/1","https://example.invalid/example/repo/pull/2"],
	  "created_at":"2026-12-23T04:26:40.000Z","updated_at":"2026-12-24T08:13:20.000Z","closed_at":null,
	  "version":3,"last_event_id":"e101"
	}`), &want); err != nil {
		t.Fatalf("expected item: %v", err)
	}
	if !reflect.DeepEqual(bot.Items[0], want) {
		t.Fatalf("projected item mismatch\n got: %v\nwant: %v", bot.Items[0], want)
	}
}

// list_items with worker_waits reads Orca's full worker record through the
// real CLI adapter: a live worker whose agent is blocked (a Claude chat worker
// at a permission prompt) waits on a human, a working one does not.
func TestToolCallListItemsSaysWhichWorkerWaitsOnAHuman(t *testing.T) {
	o := fake.NewOrca("")
	o.SetItems("Developer", []orca.Item{
		{Number: 7, Title: "Blocked", Status: "in_progress", Links: []orca.ItemLink{{Kind: "dispatch", Ref: "ctx_0000000000b1", State: "working"}}},
		{Number: 8, Title: "Working", Status: "in_progress", Links: []orca.ItemLink{{Kind: "dispatch", Ref: "ctx_0000000000b2", State: "working"}}},
	})
	o.SetWorker("ctx_0000000000b1", orca.Worker{DispatchID: "ctx_0000000000b1", State: "ready", Stage: "input_accepted", Liveness: "live", AgentState: "blocked"})
	o.SetWorker("ctx_0000000000b2", orca.Worker{DispatchID: "ctx_0000000000b2", State: "ready", Stage: "input_accepted", Liveness: "live", AgentState: "working"})
	d := startLocal(t, o, nil)
	d.router.ToolCall("tc_waits", "list_items", "ws:test/"+fake.DeveloperBotID,
		map[string]any{"bots": []string{fake.DeveloperBotID}, "worker_waits": true}, 5000)
	if !fake.WaitFor(5*time.Second, func() bool { return len(d.router.ToolResults()) == 1 }) {
		t.Fatal("the device did not answer list_items")
	}
	result := d.router.ToolResults()[0]
	var call struct {
		StructuredContent struct {
			Bots []struct {
				Items []struct {
					Workers []struct {
						Dispatch       string `json:"dispatch"`
						WaitingOnHuman string `json:"waiting_on_human"`
					} `json:"workers"`
				} `json:"items"`
			} `json:"bots"`
		} `json:"structuredContent"`
	}
	if err := json.Unmarshal(result.Result, &call); err != nil || !result.OK || len(call.StructuredContent.Bots) != 1 {
		t.Fatalf("tool_result = %+v (%v)", result, err)
	}
	got := map[string]string{}
	for _, item := range call.StructuredContent.Bots[0].Items {
		for _, worker := range item.Workers {
			got[worker.Dispatch] = worker.WaitingOnHuman
		}
	}
	if want := map[string]string{"ctx_0000000000b1": "yes", "ctx_0000000000b2": "no"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("waiting_on_human = %v, want %v", got, want)
	}
}
