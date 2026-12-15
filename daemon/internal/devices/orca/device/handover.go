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

// RouterInbox is handoff.Inbox over the router: the daemon reads the messages
// its Agents' inbox still has unnotified and tells the router after a send. It
// never advances the read position: that belongs to the bot.
type RouterInbox struct {
	Caller *host.Caller
}

// Unread implements handoff.Inbox.
func (r RouterInbox) Unread(ctx context.Context, agentID string, limit int, cursor string) (contract.MessagePage, error) {
	args := map[string]any{"box": "inbox", "unnotified_only": true, "limit": limit}
	if cursor != "" {
		args["cursor"] = cursor
	}
	raw, err := r.Caller.Call(ctx, agentID, "list_messages", args)
	if err != nil {
		return contract.MessagePage{}, err
	}
	var page contract.MessagePage
	if err := json.Unmarshal(raw, &page); err != nil {
		return contract.MessagePage{}, fmt.Errorf("list_messages result: %w", err)
	}
	return page, nil
}

// Notified implements handoff.Inbox.
func (r RouterInbox) Notified(ctx context.Context, agentID, messageID string) error {
	_, err := r.Caller.Call(ctx, agentID, "mark_notified", map[string]any{"message_id": messageID})
	return err
}

// OrcaHandover is handoff.Handover for Orca bots: it re-reads the bot list to
// pin the bot (a stale snapshot never routes a message), formats the
// notification and sends it through the DeliveryPort, keyed by the message.
type OrcaHandover struct {
	Resolver *agents.Resolver
	Delivery DeliveryPort
}

// Hand implements handoff.Handover. The mail goes to the bot's Home Chat: the
// send names no chat, so Orca puts it in the one chat the bot always has.
func (h OrcaHandover) Hand(ctx context.Context, agentID string, msg contract.InboxMessage) error {
	bot, err := h.Resolver.Resolve(ctx, agentID, "")
	if err != nil {
		return err
	}
	subject, body := handoff.Format(msg)
	_, err = h.Delivery.Deliver(ctx, Delivery{
		IdempotencyKey: handoff.IdempotencyKey(msg.MessageID, bot.ID),
		BotID:          bot.ID,
		Subject:        subject,
		Body:           body,
	})
	return err
}
