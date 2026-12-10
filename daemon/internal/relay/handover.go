package relay

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/takezoh/agent-relay/daemon/internal/device"
	"github.com/takezoh/agent-relay/daemon/internal/handoff"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// RouterInbox is handoff.Inbox over the router: the daemon reads and
// acknowledges an Agent's inbox with the same operations a bot would call.
type RouterInbox struct {
	Caller *Caller
}

// Unread implements handoff.Inbox.
func (r RouterInbox) Unread(ctx context.Context, agentID string, limit int) ([]wire.InboxMessage, error) {
	raw, err := r.Caller.Call(ctx, agentID, "list_messages", map[string]any{"box": "inbox", "unread_only": true, "limit": limit})
	if err != nil {
		return nil, err
	}
	var page wire.MessagePage
	if err := json.Unmarshal(raw, &page); err != nil {
		return nil, fmt.Errorf("list_messages result: %w", err)
	}
	return page.Messages, nil
}

// Acknowledge implements handoff.Inbox.
func (r RouterInbox) Acknowledge(ctx context.Context, agentID, messageID string) error {
	_, err := r.Caller.Call(ctx, agentID, "acknowledge", map[string]any{"message_id": messageID})
	return err
}

// OrcaHandover is handoff.Handover for Orca bots: it re-reads the bot list to
// pin the bot (a stale snapshot never routes a message), formats the mail and
// sends it through the DeliveryPort, keyed by the message.
type OrcaHandover struct {
	Resolver *device.Resolver
	Delivery DeliveryPort
	// ToolName is the Local MCP server name registered with the bots; the mail
	// tells the bot which tool answers.
	ToolName string
}

// Hand implements handoff.Handover.
func (h OrcaHandover) Hand(ctx context.Context, agentID string, msg wire.InboxMessage) error {
	bot, err := h.Resolver.Resolve(ctx, agentID, "")
	if err != nil {
		return err
	}
	subject, body := handoff.Format(msg, h.ToolName)
	_, err = h.Delivery.Deliver(ctx, Delivery{
		IdempotencyKey: handoff.IdempotencyKey(msg.MessageID, bot.ID),
		BotID:          bot.ID,
		Subject:        subject,
		Body:           body,
	})
	return err
}
