package main

// The local end-to-end test: the whole delivery → reply cycle runs against the
// fakes in daemon/internal/relay/fake. No network, no Orca process, no
// Cloudflare: `go test ./...` is the daily verification, and the owner's
// machine is not involved.
//
// Covered here:
//   - hello carries the bot snapshot from the "Orca" port
//   - a dispatch frame is delivered through the daemon (daemon-stage ack)
//   - the send needs `--on orca.sbx`: the adapter learns it from the refusal
//     and retries exactly once (the fake records both attempts)
//   - the orca-stage ack reports Orca's message id (state: delivered)
//   - the bot's answer comes back as a reply frame, on the primary path (the
//     Local MCP tool) and on the fallback path (the mailbox), and an answer seen
//     on both paths is one message
//   - a failure injected into the send is visible as a nack, not a reply

import (
	"context"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/relay"
	"github.com/takezoh/agent-relay/daemon/internal/relay/fake"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// localLoop is one running daemon in memory.
type localLoop struct {
	transport *fake.Transport
	clock     *fake.Clock
	state     *dispatch.MemoryStore
	engine    *dispatch.Engine
	// accept is the Local MCP `send_message` handler: the primary reply path.
	accept func(ctx context.Context, replyTo, content, kind string) (localmcp.Accepted, error)
}

// startLocalLoop runs the loop against the fakes: mailbox polling is on only
// when the test asks for it (the daemon's --orca-mailbox is opt-in).
func startLocalLoop(t *testing.T, orcaFake *fake.Orca, sender, mailbox string) *localLoop {
	t.Helper()

	transport := fake.NewTransport()
	clock := fake.NewClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	state := fake.NewState()

	cli := orcaFake.CLI()
	cli.From = sender
	engine, resolver := relay.NewEngine(relay.EngineOptions{
		Delivery:    relay.OrcaDelivery{Orca: cli},
		Orca:        cli,
		State:       state,
		Clock:       clock,
		SnapshotTTL: time.Minute,
		SendType:    "question",
		ToolName:    "agent_relay",
	})

	replyPorts := mailboxPorts(cli, mailbox, nil)

	loop := &localLoop{transport: transport, clock: clock, state: state, engine: engine}
	sink := &replySink{}
	loop.accept = acceptReply(engine, sink.deliver, func(string, ...any) {})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- relay.Run(ctx, relay.Options{
			Engine:        engine,
			Resolver:      resolver,
			URL:           "wss://relay.invalid/ws/device",
			ClientID:      "test-client-id",
			DeviceName:    "local-test-device",
			Platform:      "test/test",
			DaemonVersion: "test",
			Replies:       replyPorts,
			ReplyPoll:     5 * time.Millisecond,
			Heartbeat:     time.Hour,
			BaseDelay:     5 * time.Millisecond,
			MaxDelay:      10 * time.Millisecond,
			Clock:         clock,
			Log:           func(string, ...any) {},
			Transport:     transport,
			OnClient: func(send func(any) error) {
				sink.set(func(frame wire.Reply) error { return send(frame) })
			},
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	// Wait until the loop has connected (the fake only accepts one).
	deadline := time.Now().Add(5 * time.Second)
	for transport.Connects() == 0 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	return loop
}

func TestLocalDeliveryAndReplyCycle(t *testing.T) {
	orcaFake := fake.NewOrca("orca.sbx")
	loop := startLocalLoop(t, orcaFake, "", "term_local_test")
	transport := loop.transport

	if connects := transport.Connects(); connects != 1 {
		t.Fatalf("connections = %d, want 1", connects)
	}
	// hello carried the bot snapshot (the Orca port's bot list).
	hello := transport.Hello()
	if len(hello.Bots) != 1 || hello.Bots[0].BotID != fake.DeveloperBotID {
		t.Fatalf("hello bots = %+v", hello.Bots)
	}

	const requestID = "msg_local_0001"
	if err := transport.Dispatch(requestID, fake.DeveloperBotID, "run the test"); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	if !transport.WaitForState(requestID, "reply_received", 5*time.Second) {
		t.Fatalf("state = %q (timeline %v), want reply_received", transport.StateOf(requestID), transport.Timeline(requestID))
	}

	// queued -> dispatching -> delivered -> reply_received, in that order.
	timeline := transport.Timeline(requestID)
	want := []string{"queued", "dispatching", "delivered", "reply_received"}
	for i, state := range want {
		if i >= len(timeline) || timeline[i] != state {
			t.Fatalf("timeline = %v, want %v", timeline, want)
		}
	}

	// Both ack stages arrived, and the orca stage carried Orca's message id.
	acks := transport.Acks(requestID)
	if len(acks) != 2 || acks[0] != "daemon" || acks[1] != "orca" {
		t.Fatalf("acks = %v, want [daemon orca]", acks)
	}
	if got := transport.OrcaMessageID(requestID); got != "orca_msg_0001" {
		t.Fatalf("orca message id = %q", got)
	}

	// The `--on` resolution ran for real: one refusal, then one accepted send.
	attempts := orcaFake.Attempts()
	if len(attempts) != 2 {
		t.Fatalf("send attempts = %d, want 2 (refusal + retry): %+v", len(attempts), attempts)
	}
	if attempts[0].On != "" {
		t.Fatalf("the first attempt must not guess a server: %+v", attempts[0])
	}
	if attempts[1].On != "orca.sbx" {
		t.Fatalf("the retry must carry --on orca.sbx: %+v", attempts[1])
	}
	if got := orcaFake.Sent(); len(got) != 1 || got[0].From != "" {
		t.Fatalf("mailbox-only setup should send once without --from: %+v", got)
	}

	// The bot's answer reached the Worker as a reply frame (the inbox).
	inbox := transport.Inbox()
	if len(inbox) != 1 {
		t.Fatalf("inbox = %+v", inbox)
	}
	if inbox[0].RequestID != requestID || inbox[0].Body != orcaFake.ReplyBody {
		t.Fatalf("reply = %+v", inbox[0])
	}

	// The outbox kept the record (state machine, not just frames), and it says
	// the answer came in on the mailbox.
	rec, ok := loop.state.Get(requestID)
	if !ok || loop.state.Len() != 1 {
		t.Fatalf("outbox records = %d", loop.state.Len())
	}
	if len(rec.Replies) != 1 || rec.Replies[0].Via != dispatch.ViaMailbox {
		t.Fatalf("reply path = %+v", rec.Replies)
	}
}

// The harness has to be able to fail: a send the CLI refuses must show up as a
// nack and no reply — not as a silently accepted delivery. This is the injection
// that proves the E2E checks the behaviour and not just the plumbing.
func TestLocalCycleDetectsAFailedSend(t *testing.T) {
	orcaFake := fake.NewOrca("orca.sbx")
	// The send is refused no matter what: a bot that is gone. The harness must
	// turn that into a nack with no reply, not into a silent success.
	orcaFake.RefuseAll = true

	loop := startLocalLoop(t, orcaFake, "", "term_local_test")
	const requestID = "msg_local_0002"
	if err := loop.transport.Dispatch(requestID, fake.DeveloperBotID, "boom"); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	if !loop.transport.WaitForState(requestID, "nacked", 5*time.Second) {
		t.Fatalf("state = %q (timeline %v), want nacked", loop.transport.StateOf(requestID), loop.transport.Timeline(requestID))
	}
	if got := loop.transport.Inbox(); len(got) != 0 {
		t.Fatalf("a failed send must not produce a reply: %+v", got)
	}
	if got := orcaFake.Sent(); len(got) != 0 {
		t.Fatalf("orca accepted %d sends, want 0", len(got))
	}
}

// The primary reply path: the bot calls the Local MCP tool with the reply_to it
// was given, and the answer becomes a reply frame without any mailbox.
func TestToolReplyReachesTheInboxWithoutMailbox(t *testing.T) {
	orcaFake := fake.NewOrca("") // this computer: no --on, one attempt
	orcaFake.NoReply = true      // the bot answers through the tool, not the mailbox
	loop := startLocalLoop(t, orcaFake, "term_sender", "")

	const requestID = "msg_local_0003"
	if err := loop.transport.Dispatch(requestID, fake.DeveloperBotID, "answer through the tool"); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !loop.transport.WaitForState(requestID, "delivered", 5*time.Second) {
		t.Fatalf("state = %q, want delivered", loop.transport.StateOf(requestID))
	}

	if sent := orcaFake.Sent(); len(sent) != 1 || sent[0].From != "term_sender" {
		t.Fatalf("expected delivery from term_sender, got %+v", sent)
	}

	accepted, err := loop.accept(context.Background(), requestID, "done from the tool", "reply")
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if accepted.State != string(dispatch.StateReplyReceived) {
		t.Fatalf("accepted = %+v", accepted)
	}
	if !loop.transport.WaitForState(requestID, "reply_received", 5*time.Second) {
		t.Fatalf("state = %q (timeline %v)", loop.transport.StateOf(requestID), loop.transport.Timeline(requestID))
	}
	inbox := loop.transport.Inbox()
	if len(inbox) != 1 || inbox[0].Body != "done from the tool" {
		t.Fatalf("inbox = %+v", inbox)
	}
	rec, _ := loop.state.Get(requestID)
	if len(rec.Replies) != 1 || rec.Replies[0].Via != dispatch.ViaMCPTool {
		t.Fatalf("reply path = %+v", rec.Replies)
	}
}

// A bot that answers both ways (the tool, then the mailbox — or the other way
// round) is one answer, not two messages.
func TestBothReplyPathsFoldIntoOneAnswer(t *testing.T) {
	orcaFake := fake.NewOrca("")
	orcaFake.NoReply = true
	loop := startLocalLoop(t, orcaFake, "", "term_local_test")

	const requestID = "msg_local_0004"
	if err := loop.transport.Dispatch(requestID, fake.DeveloperBotID, "answer twice"); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !loop.transport.WaitForState(requestID, "delivered", 5*time.Second) {
		t.Fatalf("state = %q, want delivered", loop.transport.StateOf(requestID))
	}

	const body = "the same answer on both paths"
	if _, err := loop.accept(context.Background(), requestID, body, "reply"); err != nil {
		t.Fatalf("tool reply: %v", err)
	}
	// The mailbox now reports the same answer for the same request.
	orcaFake.QueueReply(loop.transport.OrcaMessageID(requestID), body)
	if got := orcaFake.PendingMail(); got != 1 {
		t.Fatalf("the fake mailbox must hold the queued answer, has %d", got)
	}

	// The mailbox poll ran (it consumed the mail) and folded the answer.
	polled := time.Now().Add(5 * time.Second)
	for orcaFake.PendingMail() > 0 && time.Now().Before(polled) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := orcaFake.PendingMail(); got != 0 {
		t.Fatalf("the mailbox was never polled: %d mail(s) pending", got)
	}
	// Give the poll a few more rounds: a second frame would show up.
	time.Sleep(50 * time.Millisecond)

	inbox := loop.transport.Inbox()
	if len(inbox) != 1 {
		t.Fatalf("the same answer on both paths must be one message, got %+v", inbox)
	}
	rec, _ := loop.state.Get(requestID)
	if len(rec.Replies) != 1 {
		t.Fatalf("the outbox must keep one answer: %+v", rec.Replies)
	}
}

// Neither path answers: the request stays delivered and the inbox stays empty.
func TestNoReplyLeavesTheRequestDelivered(t *testing.T) {
	orcaFake := fake.NewOrca("")
	orcaFake.NoReply = true
	loop := startLocalLoop(t, orcaFake, "", "term_local_test")

	const requestID = "msg_local_0005"
	if err := loop.transport.Dispatch(requestID, fake.DeveloperBotID, "nobody answers"); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if !loop.transport.WaitForState(requestID, "delivered", 5*time.Second) {
		t.Fatalf("state = %q, want delivered", loop.transport.StateOf(requestID))
	}
	time.Sleep(60 * time.Millisecond)
	if state := loop.transport.StateOf(requestID); state != "delivered" {
		t.Fatalf("state = %q, want delivered (no reply arrived)", state)
	}
	if influx := loop.transport.Inbox(); len(influx) != 0 {
		t.Fatalf("inbox = %+v, want empty", influx)
	}
}
