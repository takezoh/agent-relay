package dispatch

import (
	"context"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// An error frame for a delivered message means the router has no row for it.
// The daemon must stop calling that delivery a success; unknown is the honest
// local state (a later reply still resolves it).
func TestRouterErrorMarksDeliveryUnknown(t *testing.T) {
	engine := newEngine(t, &fakeSender{result: SendResult{Receipt: orcaID}})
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
	engine := newEngine(t, &fakeSender{result: SendResult{Receipt: orcaID}})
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
	engine := newEngine(t, &fakeSender{result: SendResult{Receipt: orcaID}})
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
