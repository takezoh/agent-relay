package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

func TestObservedAtIsRFC3339OrAbsent(t *testing.T) {
	if got := observedAt(time.Time{}); got != "" {
		t.Fatalf("a zero time must be omitted (no observation claim), got %q", got)
	}
	when := time.Date(2026, 12, 6, 11, 59, 58, 0, time.FixedZone("JST", 9*60*60))
	if got := observedAt(when); got != "2026-12-06T02:59:58Z" {
		t.Fatalf("observedAt = %q, want the same instant in UTC", got)
	}
}

// agents_refresh is one re-read of `orca bot list --json`: the answer is the
// declared Agents (with the observation time) or a classified failure. Silence
// is not an option: the router cannot tell it apart from a lost frame.
func TestAgentsRefreshAnswersWithASnapshotOrAFailure(t *testing.T) {
	botID := "c915bfa1-c423-4deb-96f3-3552d45f0222"
	quiet := func(string, ...any) {}
	all := func(bots []orca.Bot) []contract.Agent { return agents.Agents(bots) }

	fresh := agents.New(func(context.Context) ([]orca.Bot, error) {
		return []orca.Bot{{ID: botID, Name: "Developer", Specialty: "coding"}}, nil
	}, time.Hour)
	snapshot, ok := AgentsRefresh(context.Background(), fresh, all, quiet).(contract.AgentsSnapshot)
	if !ok || snapshot.ObservedAt == "" || len(snapshot.Agents) != 1 || snapshot.Agents[0].AgentID != botID {
		t.Fatalf("snapshot = %+v (%v)", snapshot, ok)
	}

	none := func([]orca.Bot) []contract.Agent { return nil }
	empty, _ := AgentsRefresh(context.Background(), fresh, none, quiet).(contract.AgentsSnapshot)
	if empty.Agents == nil || len(empty.Agents) != 0 {
		t.Fatalf("a bot that is not declared is left out, and the list is still a list: %+v", empty)
	}

	timedOut := agents.New(func(context.Context) ([]orca.Bot, error) {
		return nil, fmt.Errorf("orca bot list: %w after 120s", orca.ErrTimeout)
	}, time.Hour)
	failure, ok := AgentsRefresh(context.Background(), timedOut, all, quiet).(contract.AgentsRefreshFailed)
	if !ok || failure.Code != "cli_timeout" || failure.Reason == "" {
		t.Fatalf("failure = %+v (%v)", failure, ok)
	}

	broken := agents.New(func(context.Context) ([]orca.Bot, error) {
		return nil, errors.New("orca bot list exited 1: boom")
	}, time.Hour)
	failure, ok = AgentsRefresh(context.Background(), broken, all, quiet).(contract.AgentsRefreshFailed)
	if !ok || failure.Code != "bot_list_failed" {
		t.Fatalf("an Orca CLI error must be bot_list_failed, got %+v (%v)", failure, ok)
	}
}

// The caller matches answers to calls, reports refusals as CallError, and ends
// waiting calls when the socket is replaced.
func TestCallerMatchesAnswersAndFailsOnLinkLoss(t *testing.T) {
	sent := make(chan contract.AgentCall, 4)
	caller := NewCaller(func(frame any) error {
		sent <- frame.(contract.AgentCall)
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
	if call.Op != "list_messages" || call.AgentID != "bot" || string(call.Args) != `{"unread_only":true}` {
		t.Fatalf("call = %+v", call)
	}
	caller.Resolve(contract.Inbound{Type: contract.TypeAgentResult, CallID: call.CallID, OK: true, Result: json.RawMessage(`{"messages":[]}`)})
	if got := <-done; got.err != nil || string(got.raw) != `{"messages":[]}` {
		t.Fatalf("got %+v", got)
	}

	go func() {
		raw, err := caller.Call(context.Background(), "bot", "acknowledge", map[string]any{"message_id": "msg_0123456789ab"})
		done <- outcome{raw, err}
	}()
	call = <-sent
	caller.Resolve(contract.Inbound{Type: contract.TypeAgentResult, CallID: call.CallID, Error: &contract.CallError{Code: "message_not_found", Status: 404}})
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
