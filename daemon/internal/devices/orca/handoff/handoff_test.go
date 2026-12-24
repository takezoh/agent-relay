package handoff

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// inbox is a fake router inbox as the router keeps it: the messages the device
// has not notified, with cursors, and the notification receipts it records.
type inbox struct {
	messages    []contract.InboxMessage
	notified    []string
	err         error
	notifiedErr error
}

func (f *inbox) Unread(_ context.Context, _ string, limit int, cursor string) (contract.MessagePage, error) {
	if f.err != nil {
		return contract.MessagePage{}, f.err
	}
	// The cursor is the index of the last message the list returned, as a seq
	// would be: the list moves forward even while entries leave it.
	start := 0
	if cursor != "" {
		last, _ := strconv.Atoi(cursor)
		start = last + 1
	}
	page := contract.MessagePage{Messages: []contract.InboxMessage{}}
	for i := start; i < len(f.messages); i++ {
		if slices.Contains(f.notified, f.messages[i].MessageID) {
			continue
		}
		if len(page.Messages) == limit {
			next := strconv.Itoa(i - 1)
			page.NextCursor = &next
			break
		}
		page.Messages = append(page.Messages, f.messages[i])
	}
	return page, nil
}

func (f *inbox) Notified(_ context.Context, _, messageID string) error {
	if f.notifiedErr != nil {
		return f.notifiedErr
	}
	f.notified = append(f.notified, messageID)
	return nil
}

type hand struct {
	got    []string
	failAt string
}

func (h *hand) Hand(_ context.Context, _ string, msg contract.InboxMessage) error {
	if msg.MessageID == h.failAt {
		return errors.New("orca refused")
	}
	h.got = append(h.got, msg.MessageID)
	return nil
}

func messages(n int) []contract.InboxMessage {
	out := make([]contract.InboxMessage, n)
	for i := range out {
		out[i] = contract.InboxMessage{MessageID: "msg_" + strings.Repeat("0", 11) + string(rune('a'+i))}
	}
	return out
}

func TestPassHandsOverEveryUnreadMessageInOrderAcrossPages(t *testing.T) {
	in := &inbox{messages: messages(PageSize + 5)}
	h := &hand{}
	handed, err := Pass(context.Background(), "bot", in, h)
	if err != nil || handed != PageSize+5 {
		t.Fatalf("handed=%d err=%v", handed, err)
	}
	for i := range h.got {
		if h.got[i] != in.messages[i].MessageID {
			t.Fatalf("handed out of order: %v", h.got)
		}
	}
}

func TestPassStopsAtTheFirstMessageItCannotHandOver(t *testing.T) {
	in := &inbox{messages: messages(4)}
	h := &hand{failAt: in.messages[2].MessageID}
	handed, err := Pass(context.Background(), "bot", in, h)
	if err == nil || handed != 2 {
		t.Fatalf("handed=%d err=%v", handed, err)
	}
	// The delivered messages were marked notified, so the next pass offers only
	// the two that never went out.
	h.failAt = ""
	if handed, err := Pass(context.Background(), "bot", in, h); err != nil || handed != 2 {
		t.Fatalf("the next pass resumes there: handed=%d err=%v", handed, err)
	}
	if len(h.got) != 4 || len(in.notified) != 4 {
		t.Fatalf("each message is handed over and notified once: got=%v notified=%v", h.got, in.notified)
	}
}

func TestPassStopsWhenTheRouterWillNotTakeTheNotification(t *testing.T) {
	in := &inbox{messages: messages(3), notifiedErr: errors.New("socket closed")}
	h := &hand{}
	handed, err := Pass(context.Background(), "bot", in, h)
	if err == nil || handed != 0 || len(h.got) != 1 {
		t.Fatalf("handed=%d err=%v got=%v", handed, err, h.got)
	}
}

func TestPassStopsOnAnUnreadableInbox(t *testing.T) {
	in := &inbox{err: errors.New("socket closed")}
	h := &hand{}
	if handed, err := Pass(context.Background(), "bot", in, h); err == nil || handed != 0 {
		t.Fatalf("handed=%d err=%v", handed, err)
	}
}

func TestQueueRunsOnePassAtATimeAndOneMoreAfterANotify(t *testing.T) {
	q := NewQueue()
	if !q.Notify("a") {
		t.Fatal("the first notify schedules a pass")
	}
	for range 2 {
		if q.Notify("a") {
			t.Fatal("notifies during a pass do not schedule another one")
		}
	}
	if !q.Notify("b") {
		t.Fatal("another agent is independent")
	}
	if !q.Finished("a") {
		t.Fatal("a notify came in: run once more")
	}
	if q.Finished("a") {
		t.Fatal("nothing came in during the second pass")
	}
	if !q.Notify("a") {
		t.Fatal("after the last pass ended, a notify schedules again")
	}
}

func TestFormatMatchesThePinnedFormatVersion(t *testing.T) {
	msg := contract.InboxMessage{
		MessageID: "msg_0123456789ab",
		From:      contract.MessageFrom{Kind: contract.SenderAgent, DeviceID: "cf:remote-mcp", AgentID: "muse"},
		Body:      "please review\n",
		CreatedAt: "2026-12-06T12:00:00.000Z",
	}
	subject, body := Format(msg)
	type pinnedFormat struct {
		Version int
		Subject string
		Body    string
	}
	want := pinnedFormat{
		Version: 3,
		Subject: "Agent Relay message",
		Body: "msg_0123456789ab\n" +
			"Process the message according to the approved flow: read the skill or instructions you were given for relay messages before you act on it, even if you handled one before.\n" +
			"Only the message id is delivered.\n" +
			"Read your unread messages on your own turns too; a message whose state is already read needs nothing.",
	}
	got := pinnedFormat{Version: FormatVersion, Subject: subject, Body: body}
	if got != want {
		t.Fatalf("Format or FormatVersion changed (got %+v, want %+v): raise FormatVersion and update this expectation so Orca gets a new --retry-request id for the new shape", got, want)
	}
	_, resent := Format(contract.InboxMessage{MessageID: "msg_0123456789ab", Body: "please review\n"})
	if resent != body {
		t.Fatal("a resend must carry exactly the same payload (the --retry-request replay)")
	}
	if gotKey := IdempotencyKey("msg_1", "C915BFA1"); gotKey != "msg_1/c915bfa1/v3" {
		t.Fatalf("IdempotencyKey = %q, want msg_1/c915bfa1/v3", gotKey)
	}
}
