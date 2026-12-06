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
//   - the bot's answer comes back through reply polling and reaches the Worker
//     as a `reply` frame (state: reply_received)
//   - a failure injected into the send is visible as a nack, not a reply

import (
	"context"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/relay"
	"github.com/takezoh/agent-relay/daemon/internal/relay/fake"
)

func startLocalLoop(t *testing.T, orcaFake *fake.Orca) (*fake.Transport, *fake.Clock, *demoStore, context.CancelFunc) {
	t.Helper()

	transport := fake.NewTransport()
	clock := fake.NewClock(time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC))
	state := fake.NewState()

	engine, resolver := relay.NewEngine(relay.EngineOptions{
		Orca:        orcaFake.CLI(),
		State:       state,
		Clock:       clock,
		SnapshotTTL: time.Minute,
		SendType:    "question",
		ToolName:    "agent_relay",
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- relay.Run(ctx, relay.Options{
			Engine:        engine,
			Resolver:      resolver,
			Orca:          orcaFake.CLI(),
			URL:           "wss://relay.invalid/ws/device",
			ClientID:      "test-client-id",
			DeviceName:    "local-test-device",
			Platform:      "test/test",
			DaemonVersion: "test",
			Terminal:      "term_local_test",
			ReplyPoll:     5 * time.Millisecond,
			Heartbeat:     time.Hour,
			BaseDelay:     5 * time.Millisecond,
			MaxDelay:      10 * time.Millisecond,
			Clock:         clock,
			Log:           func(string, ...any) {},
			Transport:     transport,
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
	return transport, clock, &demoStore{state: state}, cancel
}

// demoStore exposes the outbox for assertions.
type demoStore struct {
	state interface {
		Len() int
	}
}

func TestLocalDeliveryAndReplyCycle(t *testing.T) {
	orcaFake := fake.NewOrca("orca.sbx")
	transport, _, store, _ := startLocalLoop(t, orcaFake)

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
	if got := orcaFake.Sent(); len(got) != 1 {
		t.Fatalf("orca accepted %d sends, want 1", len(got))
	}

	// The bot's answer reached the Worker as a reply frame (the inbox).
	inbox := transport.Inbox()
	if len(inbox) != 1 {
		t.Fatalf("inbox = %+v", inbox)
	}
	if inbox[0].RequestID != requestID || inbox[0].Body != orcaFake.ReplyBody {
		t.Fatalf("reply = %+v", inbox[0])
	}

	// The outbox kept the record (state machine, not just frames).
	if store.state.Len() != 1 {
		t.Fatalf("outbox records = %d", store.state.Len())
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

	transport, _, _, _ := startLocalLoop(t, orcaFake)
	const requestID = "msg_local_0002"
	if err := transport.Dispatch(requestID, fake.DeveloperBotID, "boom"); err != nil {
		t.Fatalf("dispatch: %v", err)
	}

	if !transport.WaitForState(requestID, "nacked", 5*time.Second) {
		t.Fatalf("state = %q (timeline %v), want nacked", transport.StateOf(requestID), transport.Timeline(requestID))
	}
	if got := transport.Inbox(); len(got) != 0 {
		t.Fatalf("a failed send must not produce a reply: %+v", got)
	}
	if got := orcaFake.Sent(); len(got) != 0 {
		t.Fatalf("orca accepted %d sends, want 0", len(got))
	}
}
