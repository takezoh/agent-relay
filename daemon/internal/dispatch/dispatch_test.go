package dispatch

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/orca-remote-mcp-muse/daemon/internal/device"
	"github.com/takezoh/orca-remote-mcp-muse/daemon/internal/orca"
	"github.com/takezoh/orca-remote-mcp-muse/daemon/internal/protocol"
)

const (
	botID  = "c915bfa1-c423-4deb-96f3-3552d45f0222"
	msgID  = "msg_0123456789ab"
	orcaID = "msg_0219ae473770"
)

type fakeSender struct {
	calls  []orca.SendRequest
	result orca.SendResult
	err    error
	onSend func(req orca.SendRequest) (orca.SendResult, error)
}

func (f *fakeSender) send(_ context.Context, req orca.SendRequest) (orca.SendResult, error) {
	f.calls = append(f.calls, req)
	if f.onSend != nil {
		return f.onSend(req)
	}
	return f.result, f.err
}

func newEngine(t *testing.T, sender *fakeSender) *Engine {
	t.Helper()
	fixed := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	return &Engine{
		Resolve: func(context.Context, string, string) (orca.Bot, error) {
			return orca.Bot{ID: botID, Name: "Developer"}, nil
		},
		Send:  sender.send,
		Store: NewMemoryStore(100),
		Now:   func() time.Time { return fixed },
	}
}

func dispatchFrame(id string) protocol.Inbound {
	return protocol.Inbound{
		Type:    protocol.TypeDispatch,
		Attempt: 1,
		Message: &protocol.Message{
			MessageID: id,
			BotID:     botID,
			Subject:   "CI is red",
			Body:      "please look",
		},
	}
}

func TestDispatchDeliversAndAcks(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID, RequestID: orcaID}}
	engine := newEngine(t, sender)

	out := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if out.Ack == nil {
		t.Fatalf("expected an ack, got %+v", out)
	}
	if out.Ack.MessageID != msgID || out.Ack.OrcaMessageID != orcaID || out.Ack.RequestID != orcaID {
		t.Fatalf("ack = %+v", out.Ack)
	}
	if len(sender.calls) != 1 || sender.calls[0].BotUUID != botID {
		t.Fatalf("send calls = %+v", sender.calls)
	}
	rec, ok := engine.Store.Get(msgID)
	if !ok {
		t.Fatal("record missing from the outbox")
	}
	if rec.State != StateDelivered || rec.OrcaMessageID != orcaID || rec.RequestID != orcaID {
		t.Fatalf("record = %+v", rec)
	}
	if rec.IdempotencyKey != msgID {
		t.Fatalf("idempotency key should default to the message id: %q", rec.IdempotencyKey)
	}
}

func TestDuplicateDispatchIsAckedWithoutSendingAgain(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine := newEngine(t, sender)

	if out := engine.HandleDispatch(context.Background(), dispatchFrame(msgID)); out.Ack == nil {
		t.Fatalf("first dispatch failed: %+v", out)
	}
	second := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if second.Ack == nil || !second.Duplicate {
		t.Fatalf("second dispatch should be a duplicate ack: %+v", second)
	}
	if second.Ack.OrcaMessageID != orcaID {
		t.Fatalf("duplicate ack must carry the original orca id: %+v", second.Ack)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("the same message must be sent once, got %d sends", len(sender.calls))
	}
}

func TestDuplicatePreventionSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	store1, err := NewFileStore(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine1 := newEngine(t, sender)
	engine1.Store = store1
	if out := engine1.HandleDispatch(context.Background(), dispatchFrame(msgID)); out.Ack == nil {
		t.Fatalf("first dispatch failed: %+v", out)
	}

	// A new process opens the same outbox and is handed the same frame.
	store2, err := NewFileStore(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	engine2 := newEngine(t, sender)
	engine2.Store = store2
	out := engine2.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if out.Ack == nil || !out.Duplicate {
		t.Fatalf("after restart the frame must be a duplicate ack: %+v", out)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("the restart must not resend, got %d sends", len(sender.calls))
	}
}

func TestUnknownOutcomeIsRecordedAndNeverResent(t *testing.T) {
	sender := &fakeSender{err: &orca.SendError{Outcome: orca.OutcomeUnknown, Code: "cli_timeout", Message: "orca cli timed out"}}
	engine := newEngine(t, sender)

	out := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if out.Nack == nil || out.Nack.Code != "unknown_outcome" {
		t.Fatalf("expected an unknown_outcome nack: %+v", out)
	}
	rec, _ := engine.Store.Get(msgID)
	if rec.State != StateUnknown {
		t.Fatalf("state = %s, want unknown", rec.State)
	}
	if rec.LastCode != "cli_timeout" {
		t.Fatalf("last code = %q", rec.LastCode)
	}

	again := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if again.Nack == nil || again.Nack.Code != "unknown_outcome" {
		t.Fatalf("a retry of an unknown message must be refused: %+v", again)
	}
	if len(sender.calls) != 1 {
		t.Fatalf("an unknown outcome must never be retried automatically, got %d sends", len(sender.calls))
	}

	// A reply is evidence that the message did arrive and resolves it.
	reply, err := engine.RecordReply(context.Background(), msgID, "done", "answer")
	if err != nil {
		t.Fatalf("RecordReply: %v", err)
	}
	if reply.Record.State != StateReplyReceived {
		t.Fatalf("state = %s", reply.Record.State)
	}
}

func TestRefusedSendCanBeRetried(t *testing.T) {
	sender := &fakeSender{err: &orca.SendError{Outcome: orca.OutcomeRefused, Code: "already_in_chat", Message: "already in that chat", Retryable: true}}
	engine := newEngine(t, sender)

	out := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if out.Nack == nil || out.Nack.Code != "already_in_chat" {
		t.Fatalf("expected the orca code in the nack: %+v", out)
	}
	rec, _ := engine.Store.Get(msgID)
	if rec.State != StateFailed || rec.Attempts != 1 {
		t.Fatalf("record = %+v", rec)
	}

	sender.err = nil
	sender.result = orca.SendResult{MessageID: orcaID}
	retry := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if retry.Ack == nil || retry.Ack.OrcaMessageID != orcaID {
		t.Fatalf("retry should deliver: %+v", retry)
	}
	if len(sender.calls) != 2 {
		t.Fatalf("expected two attempts, got %d", len(sender.calls))
	}
}

func TestResolveFailureNacksWithoutSending(t *testing.T) {
	sender := &fakeSender{}
	engine := newEngine(t, sender)
	engine.Resolve = func(context.Context, string, string) (orca.Bot, error) {
		return orca.Bot{}, device.ErrBotNotFound
	}
	out := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if out.Nack == nil || out.Nack.Code != "bot_not_found" {
		t.Fatalf("expected bot_not_found: %+v", out)
	}
	if len(sender.calls) != 0 {
		t.Fatal("nothing must be sent to an unresolved recipient")
	}
}

func TestMissingMessageIDAndNonDispatchFrames(t *testing.T) {
	engine := newEngine(t, &fakeSender{})
	bad := protocol.Inbound{Type: protocol.TypeDispatch, Message: &protocol.Message{Body: "x"}}
	if out := engine.HandleDispatch(context.Background(), bad); out.Nack == nil || out.Nack.Code != "invalid_frame" {
		t.Fatalf("expected invalid_frame: %+v", out)
	}
	if out := engine.HandleDispatch(context.Background(), protocol.Inbound{Type: "ping"}); out.Frame != nil {
		t.Fatalf("non-dispatch frames must be ignored: %+v", out)
	}
}

func TestEmptyBodyIsRefusedLocally(t *testing.T) {
	sender := &fakeSender{}
	engine := newEngine(t, sender)
	frame := dispatchFrame(msgID)
	frame.Message.Body = "   "
	out := engine.HandleDispatch(context.Background(), frame)
	if out.Nack == nil || out.Nack.Code != "empty_body" {
		t.Fatalf("expected empty_body: %+v", out)
	}
	if len(sender.calls) != 0 {
		t.Fatal("an empty body must not reach the CLI")
	}
}

func TestReplyHintIsAppendedToTheBody(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine := newEngine(t, sender)
	engine.ReplyHint = func(rec *Record) string { return "reply_to=" + rec.MessageID }
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if len(sender.calls) != 1 {
		t.Fatal("expected one send")
	}
	body := sender.calls[0].Body
	if !strings.Contains(body, "please look") || !strings.Contains(body, "reply_to="+msgID) {
		t.Fatalf("body = %q", body)
	}
}

func TestDryRunDoesNotSendOrPersist(t *testing.T) {
	sender := &fakeSender{}
	engine := newEngine(t, sender)
	engine.DryRun = true
	out := engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if out.DryRunArgs == nil {
		t.Fatalf("expected dry-run args: %+v", out)
	}
	if len(sender.calls) != 0 {
		t.Fatal("dry run must not invoke the CLI")
	}
	if engine.Store.Len() != 0 {
		t.Fatal("dry run must not persist a record")
	}
}

func TestRecordReplyByAnyKey(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine := newEngine(t, sender)
	frame := dispatchFrame(msgID)
	frame.Message.ReplyTo = "parent_msg"
	engine.HandleDispatch(context.Background(), frame)

	for _, token := range []string{msgID, orcaID, msgID} {
		out, err := engine.RecordReply(context.Background(), token, "the answer", "answer")
		if err != nil {
			t.Fatalf("RecordReply(%q): %v", token, err)
		}
		if out.Record.State != StateReplyReceived || out.Record.Reply.Body != "the answer" {
			t.Fatalf("record = %+v", out.Record)
		}
	}
}

func TestRecordReplyRejectsUnheardReplyTo(t *testing.T) {
	engine := newEngine(t, &fakeSender{})
	_, err := engine.RecordReply(context.Background(), "msg_never_dispatched", "hello", "answer")
	if !errors.Is(err, ErrUnknownReplyTo) {
		t.Fatalf("want ErrUnknownReplyTo, got %v", err)
	}
	if _, err := engine.RecordReply(context.Background(), msgID, "  ", "answer"); !errors.Is(err, ErrEmptyContent) {
		t.Fatalf("want ErrEmptyContent, got %v", err)
	}
}

func TestRecordReplyIsIdempotentButNotOverwritable(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine := newEngine(t, sender)
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))

	first, err := engine.RecordReply(context.Background(), msgID, "same", "answer")
	if err != nil || first.Duplicate {
		t.Fatalf("first reply: %+v %v", first, err)
	}
	again, err := engine.RecordReply(context.Background(), msgID, "same", "answer")
	if err != nil || !again.Duplicate {
		t.Fatalf("identical reply should be a duplicate: %+v %v", again, err)
	}
	if _, err := engine.RecordReply(context.Background(), msgID, "different", "answer"); !errors.Is(err, ErrReplyConflict) {
		t.Fatalf("want ErrReplyConflict, got %v", err)
	}
}

func TestTransitionTable(t *testing.T) {
	cases := []struct {
		from, to State
		ok       bool
	}{
		{StateReceived, StateSending, true},
		{StateReceived, StateFailed, true},
		{StateSending, StateDelivered, true},
		{StateSending, StateUnknown, true},
		{StateSending, StateFailed, true},
		{StateFailed, StateSending, true},
		{StateDelivered, StateReplyReceived, true},
		{StateUnknown, StateReplyReceived, true},
		{StateFailed, StateReplyReceived, true},
		{StateDelivered, StateSending, false},
		{StateUnknown, StateSending, false},
		{StateReplyReceived, StateSending, false},
		{StateReplyReceived, StateDelivered, false},
	}
	for _, tc := range cases {
		rec := &Record{State: tc.from}
		err := Transition(rec, tc.to, time.Now())
		if tc.ok && err != nil {
			t.Errorf("%s -> %s should be allowed: %v", tc.from, tc.to, err)
		}
		if !tc.ok {
			if !errors.Is(err, ErrIllegalTransition) {
				t.Errorf("%s -> %s should be refused, got %v", tc.from, tc.to, err)
			}
			if rec.State != tc.from {
				t.Errorf("a refused transition must not change the record: %s", rec.State)
			}
		}
	}

	rec := &Record{State: State("bogus")}
	if err := Transition(rec, StateSending, time.Now()); !errors.Is(err, ErrUnknownState) {
		t.Fatalf("want ErrUnknownState, got %v", err)
	}
}

func TestStoreEvictsSettledRecords(t *testing.T) {
	store := NewMemoryStore(2)
	now := time.Now()
	store.Put(&Record{MessageID: "a", State: StateDelivered, CreatedAt: now})
	store.Put(&Record{MessageID: "b", State: StateReplyReceived, CreatedAt: now})
	store.Put(&Record{MessageID: "c", State: StateDelivered, CreatedAt: now})
	if store.Len() != 2 {
		t.Fatalf("store keeps %d records, want 2", store.Len())
	}
	if _, ok := store.Get("b"); ok {
		t.Fatal("the oldest settled record should be evicted")
	}
}

func TestFileStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	store, err := NewFileStore(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	rec := &Record{MessageID: msgID, State: StateDelivered, OrcaMessageID: orcaID, RequestID: orcaID, IdempotencyKey: "key-1"}
	if err := store.Put(rec); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewFileStore(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reopened.FindByReplyTo(orcaID)
	if !ok {
		t.Fatal("record not reloaded")
	}
	if got.MessageID != msgID || got.State != StateDelivered {
		t.Fatalf("record = %+v", got)
	}
	if _, ok := reopened.FindByReplyTo("key-1"); !ok {
		t.Fatal("idempotency key must also find the record")
	}
}

type fakeMail struct {
	rows []orca.Mail
	err  error
}

func (f *fakeMail) Check(context.Context, string) ([]orca.Mail, error) { return f.rows, f.err }

func TestPollRepliesRecordsAndReports(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine := newEngine(t, sender)
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))

	mail := &fakeMail{rows: []orca.Mail{
		{ID: "msg_unrelated", Body: "other", RequestID: "msg_ffff"},
		{ID: "msg_5d74b9d681cb", Body: "the answer", FromHandle: "orca_session_id:abc", RequestID: orcaID},
	}}
	var sent []protocol.Reply
	send := func(reply protocol.Reply) error {
		sent = append(sent, reply)
		return nil
	}
	if err := pollOnce(context.Background(), mail, engine, "term_1", send, t.Logf); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("expected one reply frame, got %d", len(sent))
	}
	if sent[0].RequestID != orcaID || sent[0].Body != "the answer" || sent[0].FromHandle != "orca_session_id:abc" {
		t.Fatalf("reply frame = %+v", sent[0])
	}

	// The same mail must not be reported twice.
	if err := pollOnce(context.Background(), mail, engine, "term_1", send, t.Logf); err != nil {
		t.Fatalf("second pollOnce: %v", err)
	}
	if len(sent) != 1 {
		t.Fatalf("a reply must be reported once, got %d", len(sent))
	}
}

func TestMatchReplyNeedsAnExactRequestID(t *testing.T) {
	rows := []orca.Mail{{ID: "m", RequestID: "msg_1"}}
	if _, ok := MatchReply(rows, "msg_1"); !ok {
		t.Fatal("exact match not found")
	}
	if _, ok := MatchReply(rows, "msg_2"); ok {
		t.Fatal("unrelated mail must not match")
	}
	if _, ok := MatchReply(rows, ""); ok {
		t.Fatal("an empty request id must not match")
	}
}
