// Package handoff is how the daemon turns the router's inbox into Orca mail.
// Everything here is pure or works through the two small ports below, so each
// rule is tested without a socket or an Orca process.
//
// The router only says "this Agent has messages its device has not notified"
// (notify). For one Agent a pass reads those messages in inbox order and hands
// each one to the Orca bot as a notification: the message id and the text every
// delivery carries. The pass then tells the router the message was notified,
// which is the only record kept — whether a message is read belongs to the bot,
// which acknowledges it through its own tools.
//
// A pass stops at the first message it cannot hand over: the next notify (or the
// resync after a reconnect) starts again from there. There is no skipping and no
// per-message failure state: a resend after a failure is safe (the Orca send is
// keyed by the message and the notification format version, so the same shape
// replays and a new shape is a new send), and a bot that is gone stops being
// declared.
package handoff

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/protocol"
)

// Inbox is the router side of a pass, for one Agent.
type Inbox interface {
	// Unread returns up to limit messages the router still has unnotified,
	// oldest first. An empty cursor starts the list; a returned next_cursor
	// continues it.
	Unread(ctx context.Context, agentID string, limit int, cursor string) (contract.MessagePage, error)
	// Notified records that the device delivered the notification for this
	// message, so the router stops offering it.
	Notified(ctx context.Context, agentID, messageID string) error
}

// Handover gives one message to the Agent (for the daemon: one Orca send).
type Handover interface {
	// Hand delivers the notification for one message.
	Hand(ctx context.Context, agentID string, msg contract.InboxMessage) error
}

// PageSize is how many unread messages a pass reads at a time.
const PageSize = 20

// Pass reads the Agent's unnotified messages in order across pages, hands each
// one over and records that it was notified. It returns how many it delivered
// and the first error, which ends the pass. A failure leaves the message
// unnotified, so the next pass offers it again: a duplicate is cheaper than a
// miss, and the message id lets the Agent tell the two apart.
func Pass(ctx context.Context, agentID string, inbox Inbox, hand Handover) (int, error) {
	handed := 0
	cursor := ""
	for {
		page, err := inbox.Unread(ctx, agentID, PageSize, cursor)
		if err != nil {
			return handed, fmt.Errorf("list unnotified: %w", err)
		}
		for _, msg := range page.Messages {
			if err := hand.Hand(ctx, agentID, msg); err != nil {
				return handed, fmt.Errorf("hand over %s: %w", msg.MessageID, err)
			}
			if err := inbox.Notified(ctx, agentID, msg.MessageID); err != nil {
				return handed, fmt.Errorf("notified %s: %w", msg.MessageID, err)
			}
			handed++
		}
		next := ""
		if page.NextCursor != nil {
			next = *page.NextCursor
		}
		// The list ends at a nil cursor, and a cursor that does not move would
		// read the same page forever.
		if next == "" || next == cursor {
			return handed, nil
		}
		cursor = next
	}
}

// FormatVersion names the notification shape Format produces. It is part of
// the idempotency key: Orca refuses an id it has seen with a different input,
// so a change to what Format sends needs a new version and a new id, and a
// message the previous shape already delivered is notified once more.
const FormatVersion = 2

// IdempotencyKey identifies one hand-over of one message in one format to one
// bot. The Orca adapter turns it into the `--retry-request` id, so handing the
// same message over again in the same format (after a timeout or a lost
// result) replays the first send. The format version is part of the key
// because Orca refuses an id it has seen with a different input: a new shape
// needs a new id, so a message the previous shape already delivered is
// notified once more instead of being refused.
func IdempotencyKey(messageID, botID string) string {
	return fmt.Sprintf("%s/%s/v%d", messageID, strings.ToLower(botID), FormatVersion)
}

// Format is the Orca mail for one message: the notification. The mail is not
// the message; it carries the message id and the one text every delivery
// carries, and the bot reads the message itself by that id.
//
// It is deterministic, so a resend with the same --retry-request id carries
// exactly the same payload. Any change to the subject or body changes what
// Orca receives, so raise FormatVersion with it to get a new idempotency key
// and a new send for messages the old shape already delivered.
func Format(msg contract.InboxMessage) (subject, body string) {
	return "Agent Relay message", msg.MessageID + "\n" + protocol.Notice()
}

// Queue coalesces notify events per Agent: one pass at a time for an Agent,
// and a notify that arrives while its pass is waiting or running makes exactly
// one more pass run after it.
type Queue struct {
	mu      sync.Mutex
	pending map[string]bool // a pass is queued or running
	again   map[string]bool // a notify came in meanwhile
}

// NewQueue builds an empty queue.
func NewQueue() *Queue {
	return &Queue{pending: map[string]bool{}, again: map[string]bool{}}
}

// Notify records a notify. It reports whether the caller must schedule a pass
// for the Agent now (false: one is already queued or running, and it will run
// again).
func (q *Queue) Notify(agentID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.pending[agentID] {
		q.again[agentID] = true
		return false
	}
	q.pending[agentID] = true
	return true
}

// Finished is called when a pass for the Agent ends. It reports whether
// another pass must run now (a notify came in during this one).
func (q *Queue) Finished(agentID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.again[agentID] {
		delete(q.again, agentID)
		return true
	}
	delete(q.pending, agentID)
	return false
}
