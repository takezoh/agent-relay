package dispatch

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// A mail whose payload.requestId is not any message this daemon delivered must
// not become a frame. It is counted in one non-secret log line instead of being
// dropped silently.
func TestPollRepliesLogsUnknownReplyIDs(t *testing.T) {
	sender := &fakeSender{result: orca.SendResult{MessageID: orcaID}}
	engine := newEngine(t, sender)
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))

	mail := &fakeMail{rows: []orca.Mail{
		{ID: "msg_aaaaaaaaaaaa", Body: "not ours", RequestID: "msg_ffffffffffff"},
		{ID: "msg_5d74b9d681cb", Body: "the answer", RequestID: orcaID},
	}}
	var sent []wire.Reply
	var logs []string
	logf := func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	if err := pollOnce(context.Background(), mail, engine, "term_1",
		func(reply wire.Reply) error { sent = append(sent, reply); return nil }, logf); err != nil {
		t.Fatalf("pollOnce: %v", err)
	}
	if len(sent) != 1 || sent[0].RequestID != msgID {
		t.Fatalf("only the known mail may become a frame: %+v", sent)
	}
	joined := strings.Join(logs, "\n")
	if !strings.Contains(joined, "unknown reply id: 1") {
		t.Fatalf("expected one unknown reply id in the log, got %q", joined)
	}
	if strings.Contains(joined, "msg_ffffffffffff") || strings.Contains(joined, "not ours") {
		t.Fatalf("the log must carry the count only, got %q", joined)
	}
}

// An error frame for a delivered message means the router has no row for it.
// The daemon must stop calling that delivery a success; unknown is the honest
// local state (a later reply still resolves it).
func TestRouterErrorMarksDeliveryUnknown(t *testing.T) {
	engine := newEngine(t, &fakeSender{result: orca.SendResult{MessageID: orcaID}})
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))

	result, err := engine.HandleRouterError(wire.Inbound{
		Type:        wire.TypeError,
		Code:        "unknown_message",
		MessageText: msgID,
	})
	if err != nil {
		t.Fatalf("HandleRouterError: %v", err)
	}
	if !result.MarkedUnknown || result.Record == nil || result.Record.MessageID != msgID {
		t.Fatalf("result = %+v", result)
	}
	rec, ok := engine.Store.Get(msgID)
	if !ok {
		t.Fatal("record disappeared")
	}
	if rec.State != StateUnknown {
		t.Fatalf("state = %s, want unknown", rec.State)
	}
	if rec.LastCode != "unknown_message" || rec.LastError == "" {
		t.Fatalf("the error must be remembered: code=%q error=%q", rec.LastCode, rec.LastError)
	}
}

// A rejected reply frame must not undo a delivery that already has an answer.
// The reply is recorded before the frame is sent, so the request is already
// reply_received when the router complains.
func TestRouterErrorKeepsAnAnsweredRequest(t *testing.T) {
	engine := newEngine(t, &fakeSender{result: orca.SendResult{MessageID: orcaID}})
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))
	if _, err := engine.RecordReply(context.Background(), msgID, "done", "reply"); err != nil {
		t.Fatalf("RecordReply: %v", err)
	}

	result, err := engine.HandleRouterError(wire.Inbound{
		Type:        wire.TypeError,
		Code:        "unknown_message",
		MessageText: msgID,
	})
	if err != nil {
		t.Fatalf("HandleRouterError: %v", err)
	}
	if result.MarkedUnknown {
		t.Fatalf("a reply rejection must not mark the delivery unknown: %+v", result)
	}
	rec, _ := engine.Store.Get(msgID)
	if rec.State != StateReplyReceived {
		t.Fatalf("state = %s, want reply_received", rec.State)
	}
}

// An error that names nothing this daemon delivered is logged by the caller,
// but changes no record.
func TestRouterErrorWithAnUnknownIDChangesNothing(t *testing.T) {
	engine := newEngine(t, &fakeSender{result: orca.SendResult{MessageID: orcaID}})
	engine.HandleDispatch(context.Background(), dispatchFrame(msgID))

	for _, frame := range []wire.Inbound{
		{Type: wire.TypeError, Code: "unknown_message", MessageText: "msg_ffffffffffff"},
		{Type: wire.TypeError, Code: "bad_frame", MessageText: "reply needs request_id"},
		{Type: wire.TypeError, Code: "router_error", MessageText: ""},
	} {
		result, err := engine.HandleRouterError(frame)
		if err != nil {
			t.Fatalf("HandleRouterError(%+v): %v", frame, err)
		}
		if result.Record != nil || result.MarkedUnknown {
			t.Fatalf("frame %+v must resolve to nothing: %+v", frame, result)
		}
	}
	rec, _ := engine.Store.Get(msgID)
	if rec.State != StateDelivered {
		t.Fatalf("state = %s, want delivered", rec.State)
	}
}
