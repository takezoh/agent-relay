package main

import (
	"context"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

func TestNormalizedToolName(t *testing.T) {
	if got := normalizedToolName("agent-relay"); got != "agent_relay" {
		t.Fatalf("got %q", got)
	}
	if got := normalizedToolName(""); got != "agent_relay" {
		t.Fatalf("empty name should default to agent_relay, got %q", got)
	}
}

func TestRedactURLKeepsOnlySchemeAndHost(t *testing.T) {
	if got := redactURL("wss://relay.example.com/ws/device?token=secret"); got != "wss://relay.example.com" {
		t.Fatalf("got %q", got)
	}
	if got := redactURL("ws://127.0.0.1:8787"); got != "ws://127.0.0.1:8787" {
		t.Fatalf("got %q", got)
	}
}

func TestAcceptedReplyBecomesItsOwnFrame(t *testing.T) {
	store := dispatch.NewMemoryStore(10)
	if err := store.Put(&dispatch.Record{
		MessageID: "msg_0123456789ab",
		RequestID: "msg_0219ae473770",
		State:     dispatch.StateDelivered,
	}); err != nil {
		t.Fatalf("seed outbox: %v", err)
	}
	engine := &dispatch.Engine{Store: store}
	var sent []wire.Reply
	accept := acceptReply(engine, func(frame wire.Reply) error {
		sent = append(sent, frame)
		return nil
	}, func(string, ...any) {})

	ctx := context.Background()
	// A bot may have learned Orca's messageId (for example from the mailbox)
	// instead of the relay id. The outbox resolves it; the frame carries the
	// relay id either way.
	first, err := accept(ctx, "msg_0219ae473770", "looking now", "progress")
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if first.Duplicate || first.State != string(dispatch.StateReplyReceived) {
		t.Fatalf("accepted = %+v", first)
	}
	if len(sent) != 1 {
		t.Fatalf("expected one reply frame, got %d", len(sent))
	}
	if sent[0].Type != wire.TypeReply || sent[0].Kind != wire.ReplyKindProgress ||
		sent[0].RequestID != "msg_0123456789ab" || sent[0].Body != "looking now" {
		t.Fatalf("frame = %+v", sent[0])
	}

	// The same MCP call repeated (this time with the relay id) is the same
	// answer, not a second message.
	again, err := accept(ctx, "msg_0123456789ab", "looking now", "progress")
	if err != nil || !again.Duplicate {
		t.Fatalf("repeated call = %+v, %v", again, err)
	}
	if len(sent) != 1 {
		t.Fatalf("a duplicate must not be sent again, got %d frames", len(sent))
	}

	// A different answer is its own message with the same request id.
	third, err := accept(ctx, "msg_0219ae473770", "finished", "reply")
	if err != nil || third.Duplicate {
		t.Fatalf("second answer = %+v, %v", third, err)
	}
	if len(sent) != 2 || sent[1].Body != "finished" || sent[1].Kind != wire.ReplyKindReply {
		t.Fatalf("frames = %+v", sent)
	}
	if sent[1].RequestID != sent[0].RequestID {
		t.Fatalf("both answers answer the same request: %+v", sent)
	}
}
