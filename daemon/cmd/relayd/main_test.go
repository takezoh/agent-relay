package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/device"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

func TestReplyHintNamesTheNormalisedTool(t *testing.T) {
	hint := replyHint("agent-relay") // Orca normalises '-' to '_'
	body := hint(&dispatch.Record{MessageID: "msg_1"})
	if !strings.Contains(body, "mcp__agent_relay__send_message") {
		t.Fatalf("hint = %q", body)
	}
	if !strings.Contains(body, `reply_to="msg_1"`) {
		t.Fatalf("hint must carry the reply token: %q", body)
	}
}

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

func TestObservedAtIsRFC3339OrAbsent(t *testing.T) {
	if got := observedAt(time.Time{}); got != "" {
		t.Fatalf("a zero time must be omitted (no observation claim), got %q", got)
	}
	when := time.Date(2026, 12, 6, 11, 59, 58, 0, time.FixedZone("JST", 9*60*60))
	if got := observedAt(when); got != "2026-12-06T02:59:58Z" {
		t.Fatalf("observedAt = %q, want the same instant in UTC", got)
	}
}

// A `bots_refresh` request is one re-read of `orca bot list --json`: the
// answer is the snapshot (with its observation time) or a classified failure.
// Silence is not an option: the router cannot tell it apart from a lost frame.
func TestBotsRefreshAnswersWithASnapshotOrAFailure(t *testing.T) {
	botID := "c915bfa1-c423-4deb-96f3-3552d45f0222"
	quiet := func(string, ...any) {}

	fresh := device.New(func(context.Context) ([]orca.Bot, error) {
		return []orca.Bot{{ID: botID, Name: "Developer", Specialty: "coding"}}, nil
	}, time.Hour)
	answer := botsRefreshFrame(context.Background(), fresh, quiet)
	snapshot, ok := answer.(wire.BotsSnapshot)
	if !ok {
		t.Fatalf("a successful refresh must answer with a snapshot, got %T", answer)
	}
	if snapshot.Type != wire.TypeBotsSnapshot || snapshot.ObservedAt == "" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if len(snapshot.Bots) != 1 || snapshot.Bots[0].BotID != botID {
		t.Fatalf("snapshot bots = %+v", snapshot.Bots)
	}
	if _, err := time.Parse(time.RFC3339, snapshot.ObservedAt); err != nil {
		t.Fatalf("observed_at %q is not RFC 3339: %v", snapshot.ObservedAt, err)
	}

	timedOut := device.New(func(context.Context) ([]orca.Bot, error) {
		return nil, fmt.Errorf("orca bot list: %w after 120s", orca.ErrTimeout)
	}, time.Hour)
	failure, ok := botsRefreshFrame(context.Background(), timedOut, quiet).(wire.BotsRefreshFailed)
	if !ok {
		t.Fatal("a failed refresh must answer with a failure frame")
	}
	if failure.Code != "cli_timeout" || failure.Reason == "" {
		t.Fatalf("failure = %+v", failure)
	}

	broken := device.New(func(context.Context) ([]orca.Bot, error) {
		return nil, errors.New("orca bot list exited 1: boom")
	}, time.Hour)
	failure, ok = botsRefreshFrame(context.Background(), broken, quiet).(wire.BotsRefreshFailed)
	if !ok || failure.Code != "bot_list_failed" {
		t.Fatalf("an Orca CLI error must be bot_list_failed, got %+v (%v)", failure, ok)
	}
}

// The Local MCP `send_message` path is the only one a bot uses when it answers
// without the Orca mailbox: the recorded answer must also reach the router as
// its own message, once per distinct answer and not once per MCP retry.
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
