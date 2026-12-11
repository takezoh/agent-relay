package fleet

import (
	"errors"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

func TestPlanPrefersDirectHoldersAndNeverRoutesThroughAServer(t *testing.T) {
	listings := []Listing{
		// Local sees Developer only through the sbx server, and Coach directly.
		{Target: "local", Bots: []orca.Bot{
			{ID: developerID, Name: "Developer", Host: "orca.sbx"},
			{ID: coachID, Name: "Wellness Coach"},
		}},
		// sbx holds Developer directly.
		{Target: "sbx", Bots: []orca.Bot{{ID: developerID, Name: "Developer"}}},
	}
	table := Plan(listings)
	if got := table.Routes[developerID].Target; got != "sbx" {
		t.Fatalf("Developer routed via %q, want sbx", got)
	}
	if got := table.Routes[coachID].Target; got != "local" {
		t.Fatalf("Coach routed via %q, want local", got)
	}
	if len(table.Unreachable) != 0 {
		t.Fatalf("nothing should be unreachable: %+v", table.Unreachable)
	}
}

func TestPlanReportsABotOnlyBehindAServer(t *testing.T) {
	table := Plan([]Listing{{Target: "local", Bots: []orca.Bot{{ID: developerID, Name: "Developer", Host: "orca.sbx"}}}})
	if _, ok := table.Routes[developerID]; ok {
		t.Fatal("a bot only seen through a server must not be routed")
	}
	if len(table.Unreachable) != 1 || table.Unreachable[0].BotName != "Developer" ||
		!strings.Contains(table.Unreachable[0].Reason, "orca.sbx") {
		t.Fatalf("unreachable = %+v", table.Unreachable)
	}
	if reason := table.ReasonFor(developerID); !strings.Contains(reason, "orca.sbx") {
		t.Fatalf("ReasonFor = %q", reason)
	}
}

func TestPlanKeepsAFailedExecutorVisible(t *testing.T) {
	table := Plan([]Listing{
		{Target: "sbx", Err: errors.New("sbx exec: connect refused")},
		{Target: "local", Bots: []orca.Bot{{ID: coachID, Name: "Wellness Coach"}}},
	})
	if len(table.Unreachable) != 1 || table.Unreachable[0].Target != "sbx" ||
		!strings.Contains(table.Unreachable[0].Reason, "connect refused") {
		t.Fatalf("unreachable = %+v", table.Unreachable)
	}
	if reason := table.ReasonFor("00000000-0000-0000-0000-00000000000f"); reason != "no executor lists this bot" {
		t.Fatalf("unknown bot reason = %q", reason)
	}
}

func TestPlanBotsAreSortedByName(t *testing.T) {
	table := Plan([]Listing{{Target: "local", Bots: []orca.Bot{
		{ID: coachID, Name: "Wellness Coach"},
		{ID: developerID, Name: "Developer"},
	}}})
	bots := table.Bots()
	if len(bots) != 2 || bots[0].Name != "Developer" || bots[1].Name != "Wellness Coach" {
		t.Fatalf("bots = %+v", bots)
	}
}
