package host

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

func TestObservedAtIsRFC3339OrAbsent(t *testing.T) {
	if got := ObservedAt(time.Time{}); got != "" {
		t.Fatalf("a zero time must be omitted (no observation claim), got %q", got)
	}
	when := time.Date(2026, 12, 6, 11, 59, 58, 0, time.FixedZone("JST", 9*60*60))
	if got := ObservedAt(when); got != "2026-12-06T02:59:58Z" {
		t.Fatalf("observedAt = %q, want the same instant in UTC", got)
	}
}

// The caller matches answers to calls, reports refusals as CallError, and ends
// waiting calls when the socket is replaced.
func TestCallerMatchesAnswersAndFailsOnLinkLoss(t *testing.T) {
	sent := make(chan contract.Call, 4)
	caller := NewCaller(func(frame any) error {
		sent <- frame.(contract.Call)
		return nil
	}, time.Second)

	type outcome struct {
		raw json.RawMessage
		err error
	}
	done := make(chan outcome, 3)
	go func() {
		raw, err := caller.Call(context.Background(), "bot", "list_messages", map[string]any{"unread_only": true})
		done <- outcome{raw, err}
	}()
	call := <-sent
	if call.Op != "list_messages" || call.Sender.Kind != contract.SenderAgent || call.Sender.AgentID != "bot" ||
		string(call.Args) != `{"unread_only":true}` {
		t.Fatalf("call = %+v", call)
	}
	caller.Resolve(contract.Inbound{Type: contract.TypeCallResult, CallID: call.CallID, OK: true, Result: json.RawMessage(`{"messages":[]}`)})
	if got := <-done; got.err != nil || string(got.raw) != `{"messages":[]}` {
		t.Fatalf("got %+v", got)
	}

	go func() {
		raw, err := caller.Call(context.Background(), "bot", "acknowledge", map[string]any{"message_id": "msg_0123456789ab"})
		done <- outcome{raw, err}
	}()
	call = <-sent
	caller.Resolve(contract.Inbound{Type: contract.TypeCallResult, CallID: call.CallID, Error: &contract.CallError{Code: "message_not_found", Status: 404}})
	var refused *contract.CallError
	if got := <-done; !errors.As(got.err, &refused) || refused.Code != "message_not_found" {
		t.Fatalf("got %+v", got)
	}

	go func() {
		raw, err := caller.Call(context.Background(), "bot", "list_agents", nil)
		done <- outcome{raw, err}
	}()
	<-sent
	caller.FailAll()
	if got := <-done; !errors.Is(got.err, ErrLinkLost) {
		t.Fatalf("got %+v", got)
	}
}
