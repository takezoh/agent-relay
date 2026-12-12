package handoff

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// inbox is a fake router inbox with one read position, as the router keeps it.
type inbox struct {
	messages []contract.InboxMessage
	position int // index of the first unread message
	acked    []string
	ackErr   error
	stuck    bool // acknowledge does not move the position
}

func (f *inbox) Unread(_ context.Context, _ string, limit int) ([]contract.InboxMessage, error) {
	rest := f.messages[f.position:]
	if len(rest) > limit {
		rest = rest[:limit]
	}
	return append([]contract.InboxMessage(nil), rest...), nil
}

func (f *inbox) Acknowledge(_ context.Context, _ string, messageID string) error {
	if f.ackErr != nil {
		return f.ackErr
	}
	f.acked = append(f.acked, messageID)
	if f.stuck {
		return nil
	}
	for i, msg := range f.messages {
		if msg.MessageID == messageID && i+1 > f.position {
			f.position = i + 1
		}
	}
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
		out[i] = contract.InboxMessage{MessageID: "msg_" + strings.Repeat("0", 11) + string(rune('a'+i)), Body: "b"}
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
	if len(in.acked) != PageSize+5 || in.acked[0] != h.got[0] || in.acked[len(in.acked)-1] != h.got[len(h.got)-1] {
		t.Fatalf("acked=%v got=%v", in.acked, h.got)
	}
}

func TestPassStopsAtTheFirstMessageItCannotHandOver(t *testing.T) {
	in := &inbox{messages: messages(4)}
	h := &hand{failAt: in.messages[2].MessageID}
	handed, err := Pass(context.Background(), "bot", in, h)
	if err == nil || handed != 2 {
		t.Fatalf("handed=%d err=%v", handed, err)
	}
	// The position stops before the failed message: it is the next one read.
	if in.position != 2 {
		t.Fatalf("position = %d, want 2", in.position)
	}
	h.failAt = ""
	if handed, err := Pass(context.Background(), "bot", in, h); err != nil || handed != 2 {
		t.Fatalf("the next pass resumes there: handed=%d err=%v", handed, err)
	}
}

func TestPassStopsWhenAcknowledgeFails(t *testing.T) {
	in := &inbox{messages: messages(2), ackErr: errors.New("socket closed")}
	h := &hand{}
	if handed, err := Pass(context.Background(), "bot", in, h); err == nil || handed != 0 || len(h.got) != 1 {
		t.Fatalf("handed=%d err=%v got=%v", handed, err, h.got)
	}
}

func TestPassRefusesToLoopWhenThePositionDoesNotMove(t *testing.T) {
	in := &inbox{messages: messages(1), stuck: true}
	h := &hand{}
	_, err := Pass(context.Background(), "bot", in, h)
	if !errors.Is(err, ErrNoProgress) || len(h.got) != 1 {
		t.Fatalf("err=%v got=%v", err, h.got)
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

func TestFormatNamesTheSenderAndHowToAnswer(t *testing.T) {
	muse := contract.MessageFrom{Kind: contract.SenderAgent, DeviceID: "cf:remote-mcp", AgentID: "muse"}
	subject, body := Format(contract.InboxMessage{
		MessageID: "msg_0123456789ab",
		From:      muse,
		Body:      "please review\n",
		CreatedAt: "2026-12-06T12:00:00.000Z",
	}, "agent-relay")
	if subject != "Agent Relay: msg_0123456789ab" {
		t.Fatalf("subject = %q", subject)
	}
	boundary := Boundary("msg_0123456789ab", "please review\n")
	for _, want := range []string{
		"[agent-relay] from=cf:remote-mcp/muse message_id=msg_0123456789ab",
		`send_message tool of the agent_relay MCP server (mcp__agent_relay__send_message) with to="cf:remote-mcp/muse" and reply_to="msg_0123456789ab"`,
		"do not answer with an Orca reply",
		"--- begin " + boundary + " ---\nplease review\n--- end " + boundary + " ---",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body %q lacks %q", body, want)
		}
	}
	if !strings.HasPrefix(body, "[agent-relay] ") {
		t.Fatalf("the relay's header must come before the sender's text: %q", body)
	}
	_, resent := Format(contract.InboxMessage{MessageID: "msg_0123456789ab", From: muse, Body: "please review\n", CreatedAt: "2026-12-06T12:00:00.000Z"}, "agent-relay")
	if resent != body {
		t.Fatal("a resend must carry exactly the same payload (the --retry-request replay)")
	}
	if strings.Contains(body, "orchestration reply --id") {
		t.Fatalf("the mail must not offer an Orca reply: %q", body)
	}
	if IdempotencyKey("msg_1", "C915BFA1") != "msg_1/c915bfa1" {
		t.Fatal("the key is stable per message and bot")
	}
}

func TestAMessageWithoutAThreadIsItsOwnThread(t *testing.T) {
	if got := ThreadOf(contract.InboxMessage{MessageID: "msg_2", ThreadID: "msg_1"}); got != "msg_1" {
		t.Fatalf("ThreadOf = %q", got)
	}
	if got := ThreadOf(contract.InboxMessage{MessageID: "msg_2"}); got != "msg_2" {
		t.Fatalf("ThreadOf without a thread = %q", got)
	}
}
