package device

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/handoff"
)

const handoverTestMessageID = "msg_0123456789ab"

func newTestHandover(t *testing.T) (OrcaHandover, *fake.Orca) {
	t.Helper()
	o := fake.NewOrca("")
	cli := o.CLI()
	resolver := agents.New(func(ctx context.Context) ([]orca.Bot, error) {
		return cli.BotList(ctx)
	}, time.Hour)
	return OrcaHandover{Resolver: resolver, Delivery: OrcaDelivery{Orca: cli}}, o
}

func TestHandoverDeliversTheNewFormatAfterThePreviousDaemonSentTheOldOne(t *testing.T) {
	h, o := newTestHandover(t)
	ctx := context.Background()
	msg := contract.InboxMessage{
		MessageID: handoverTestMessageID,
		From:      contract.MessageFrom{Kind: contract.SenderAgent, DeviceID: "cf:remote-mcp", AgentID: "muse"},
		Body:      "please review the change\n",
		CreatedAt: "2026-12-06T12:00:00.000Z",
	}
	botID := fake.DeveloperBotID

	// The previous daemon keyed a send by message id and bot alone, and put the
	// whole message in the body. Orca still holds that receipt.
	previousKey := handoverTestMessageID + "/" + strings.ToLower(botID)
	oldBody := "please review the change\n"
	if _, err := o.CLI().SendDetailed(ctx, orca.SendRequest{
		BotUUID:        botID,
		Subject:        "Agent Relay message",
		Body:           oldBody,
		IdempotencyKey: previousKey,
	}); err != nil {
		t.Fatalf("seed the previous daemon's send: %v", err)
	}

	if err := h.Hand(ctx, botID, msg); err != nil {
		t.Fatalf("hand over after the old format was sent: %v", err)
	}
	_, wantBody := handoff.Format(msg)
	sent := o.Sent()
	if len(sent) != 2 {
		t.Fatalf("sent = %d, want 2 (the old send and the new notification): %+v", len(sent), sent)
	}
	if sent[1].Body != wantBody {
		t.Fatalf("new notification body = %q, want %q", sent[1].Body, wantBody)
	}
}

func TestHandoverTwiceWithinOneFormatDeliversOnce(t *testing.T) {
	h, o := newTestHandover(t)
	ctx := context.Background()
	msg := contract.InboxMessage{MessageID: handoverTestMessageID, Body: "please review the change\n"}
	botID := fake.DeveloperBotID

	for i := range 2 {
		if err := h.Hand(ctx, botID, msg); err != nil {
			t.Fatalf("hand over %d: %v", i+1, err)
		}
	}
	if len(o.Sent()) != 1 || o.Replays() != 1 {
		t.Fatalf("sent = %d, replays = %d, want one delivery and one replay", len(o.Sent()), o.Replays())
	}
}
