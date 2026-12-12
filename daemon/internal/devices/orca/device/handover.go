package device

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/handoff"
	"github.com/takezoh/agent-relay/daemon/internal/host"
	"github.com/takezoh/agent-relay/daemon/internal/threadchat"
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
	// Chats maps each relay thread to the bot chat it runs in: a thread's
	// first message starts a new chat (which loads the tool), later ones go to
	// that chat. Nil leaves the chat to Orca (the bot's Home chat).
	Chats *threadchat.Book
	// Log reports a chat that could not be remembered (optional).
	Log func(format string, args ...any)
}

// Hand implements handoff.Handover.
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
	delivery := Delivery{
		IdempotencyKey: handoff.IdempotencyKey(msg.MessageID, bot.ID),
		BotID:          bot.ID,
		Subject:        subject,
		Body:           body,
	}
	if h.Chats == nil {
		_, err = h.Delivery.Deliver(ctx, delivery)
		return err
	}

	key := threadchat.Key{BotID: bot.ID, ThreadID: handoff.ThreadOf(msg)}
	delivery.Chat = h.Chats.Target(key, msg.MessageID)
	receipt, err := h.Delivery.Deliver(ctx, delivery)
	if err != nil && delivery.Chat != threadchat.NewChat && orca.IsChatGone(err) {
		// The thread's chat is gone (closed or deleted in Orca). Orca refused,
		// so nothing was sent, and it keeps no receipt for a refusal: the same
		// request id starts the thread over in a new chat.
		h.logf("the chat of thread %s on bot %s is gone; starting a new chat", key.ThreadID, bot.ID)
		if forgetErr := h.Chats.Forget(key, delivery.Chat); forgetErr != nil {
			h.logf("thread chats: %v", forgetErr)
		}
		delivery.Chat = threadchat.NewChat
		receipt, err = h.Delivery.Deliver(ctx, delivery)
	}
	if err != nil {
		return err
	}
	// The message is delivered; failing to remember its chat must not make the
	// pass hand it over again, so it is only reported.
	if recordErr := h.Chats.Record(key, receipt.ChatID, msg.MessageID); recordErr != nil {
		h.logf("thread chats: %v", recordErr)
	}
	if delivery.Chat == threadchat.NewChat && receipt.ChatID == "" {
		h.logf("Orca did not name the new chat for thread %s on bot %s; its next message starts another", key.ThreadID, bot.ID)
	}
	return nil
}

func (h OrcaHandover) logf(format string, args ...any) {
	if h.Log != nil {
		h.Log(format, args...)
	}
}
