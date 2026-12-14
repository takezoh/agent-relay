package device

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/handoff"
	"github.com/takezoh/agent-relay/daemon/internal/host"
)

// RouterInbox is handoff.Inbox over the router: the daemon reads and
// acknowledges an Agent's inbox with the same operations a bot would call.
type RouterInbox struct {
	Caller *host.Caller
}

// Unread implements handoff.Inbox.
func (r RouterInbox) Unread(ctx context.Context, agentID string, limit int) ([]contract.InboxMessage, error) {
	raw, err := r.Caller.Call(ctx, agentID, "list_messages", map[string]any{"box": "inbox", "unread_only": true, "limit": limit})
	if err != nil {
		return nil, err
	}
	var page contract.MessagePage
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
	Files    attachmentStore
	Resolver *agents.Resolver
	Delivery DeliveryPort
	// ToolName is the Local MCP server name registered with the bots; the mail
	// tells the bot which tool answers.
	ToolName string
}

// Hand implements handoff.Handover. The mail goes to the bot's Home Chat: the
// send names no chat, so Orca puts it in the one chat the bot always has.
func (h OrcaHandover) Hand(ctx context.Context, agentID string, msg contract.InboxMessage) error {
	bot, err := h.Resolver.Resolve(ctx, agentID, "")
	if err != nil {
		return err
	}
	subject, body := handoff.Format(msg, h.ToolName)
	for _, a := range msg.Attachments {
		note, err := h.Files.receive(ctx, agentID, msg.CreatedAt, a)
		if err != nil {
			return err
		}
		body += "\n" + note
	}
	_, err = h.Delivery.Deliver(ctx, Delivery{
		IdempotencyKey: handoff.IdempotencyKey(msg.MessageID, bot.ID),
		BotID:          bot.ID,
		Subject:        subject,
		Body:           body,
	})
	return err
}
