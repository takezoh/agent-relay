package device

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
)

// agents_refresh is one re-read of `orca bot list --json`: the answer is the
// declared Agents (with the observation time) or a classified failure. Silence
// is not an option: the router cannot tell it apart from a lost frame.
func TestAgentsRefreshAnswersWithASnapshotOrAFailure(t *testing.T) {
	botID := "c915bfa1-c423-4deb-96f3-3552d45f0222"
	quiet := func(string, ...any) {}
	all := func(_ context.Context, bots []orca.Bot) []contract.Agent { return agents.Agents(bots) }

	fresh := agents.New(func(context.Context) ([]orca.Bot, error) {
		return []orca.Bot{{ID: botID, Name: "Developer", Specialty: "coding"}}, nil
	}, time.Hour)
	d := &Device{opts: Options{Resolver: fresh, Declare: all, Log: quiet}, logf: quiet}
	snapshot, ok := d.Refresh(context.Background()).(contract.AgentsSnapshot)
	if !ok || snapshot.ObservedAt == "" || len(snapshot.Agents) != 1 || snapshot.Agents[0].AgentID != botID {
		t.Fatalf("snapshot = %+v (%v)", snapshot, ok)
	}

	none := func(context.Context, []orca.Bot) []contract.Agent { return nil }
	d = &Device{opts: Options{Resolver: fresh, Declare: none, Log: quiet}, logf: quiet}
	empty, _ := d.Refresh(context.Background()).(contract.AgentsSnapshot)
	if empty.Agents == nil || len(empty.Agents) != 0 {
		t.Fatalf("a bot that is not declared is left out, and the list is still a list: %+v", empty)
	}

	timedOut := agents.New(func(context.Context) ([]orca.Bot, error) {
		return nil, fmt.Errorf("orca bot list: %w after 120s", orca.ErrTimeout)
	}, time.Hour)
	d = &Device{opts: Options{Resolver: timedOut, Declare: all, Log: quiet}, logf: quiet}
	failure, ok := d.Refresh(context.Background()).(contract.AgentsRefreshFailed)
	if !ok || failure.Code != "cli_timeout" || failure.Reason == "" {
		t.Fatalf("failure = %+v (%v)", failure, ok)
	}

	broken := agents.New(func(context.Context) ([]orca.Bot, error) {
		return nil, errors.New("orca bot list exited 1: boom")
	}, time.Hour)
	d = &Device{opts: Options{Resolver: broken, Declare: all, Log: quiet}, logf: quiet}
	failure, ok = d.Refresh(context.Background()).(contract.AgentsRefreshFailed)
	if !ok || failure.Code != "bot_list_failed" {
		t.Fatalf("an Orca CLI error must be bot_list_failed, got %+v (%v)", failure, ok)
	}
}
