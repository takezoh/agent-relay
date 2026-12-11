// Package fleet decides which Orca executor sends to which bot, and runs the
// per-executor CLI calls that decision needs.
//
// The split is deliberate. Plan is pure: it takes each executor's bot list and
// returns the routing table. Fleet is the side-effect layer: it runs
// `orca bot list --json` on every executor and hands the send to the one that
// holds the bot directly. The daemon's relay code sees only the host.OrcaPort
// interface, so Fleet replaces the single Orca CLI without touching the engine.
package fleet

import (
	"fmt"
	"sort"
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// Listing is one executor's answer to `orca bot list --json`. Err is set when
// that executor could not be read; the bots it would have held are then unknown.
type Listing struct {
	Target string
	Bots   []orca.Bot
	Err    error
}

// Route is the executor a bot is sent through, and the bot as that executor lists it.
type Route struct {
	Target string
	Bot    orca.Bot
}

// Unreachable is a bot, or an executor, that cannot be sent to directly, with the
// reason. BotID and BotName are empty when the whole executor could not be read.
type Unreachable struct {
	Target  string
	BotID   string
	BotName string
	Reason  string
}

// Table is one routing decision. Routes is keyed by the lower-case bot id.
type Table struct {
	Routes      map[string]Route
	Unreachable []Unreachable
}

// Plan routes every bot to the first executor (in listing order) that holds it
// directly. "Directly" means the bot list gives it no server: the executor's own
// Orca owns the bot. A bot that the list gives a server (`--on` territory) is
// not sent through another executor's `--on`; it is reported as unreachable
// unless some executor holds it directly.
//
// A failed executor contributes one unreachable line, because the bots it would
// have held cannot be known.
func Plan(listings []Listing) Table {
	table := Table{Routes: map[string]Route{}}
	type remote struct {
		target string
		bot    orca.Bot
	}
	var order []string
	remotes := map[string]remote{}

	for _, listing := range listings {
		if listing.Err != nil {
			table.Unreachable = append(table.Unreachable, Unreachable{
				Target: listing.Target,
				Reason: "bot list failed: " + listing.Err.Error(),
			})
			continue
		}
		for _, bot := range listing.Bots {
			key := strings.ToLower(strings.TrimSpace(bot.ID))
			if key == "" {
				continue
			}
			if bot.Host == "" {
				if _, held := table.Routes[key]; !held {
					table.Routes[key] = Route{Target: listing.Target, Bot: bot}
				}
				continue
			}
			if _, seen := remotes[key]; !seen {
				remotes[key] = remote{target: listing.Target, bot: bot}
				order = append(order, key)
			}
		}
	}

	for _, key := range order {
		if _, routed := table.Routes[key]; routed {
			continue
		}
		r := remotes[key]
		table.Unreachable = append(table.Unreachable, Unreachable{
			Target:  r.target,
			BotID:   r.bot.ID,
			BotName: r.bot.Name,
			Reason: fmt.Sprintf("the bot lives on server %q, and no executor runs the Orca that holds it directly; "+
				"add an executor (see the targets file) whose Orca lists this bot without a server", r.bot.Host),
		})
	}
	return table
}

// Bots is the union of the routed bots, sorted by name and then id, so the
// snapshot sent to the Worker is stable.
func (t Table) Bots() []orca.Bot {
	bots := make([]orca.Bot, 0, len(t.Routes))
	for _, route := range t.Routes {
		bots = append(bots, route.Bot)
	}
	sort.Slice(bots, func(i, j int) bool {
		if bots[i].Name != bots[j].Name {
			return bots[i].Name < bots[j].Name
		}
		return bots[i].ID < bots[j].ID
	})
	return bots
}

// ReasonFor explains why a bot cannot be sent to, or returns "" when it can be
// routed. A bot that no executor lists is named as such.
func (t Table) ReasonFor(botID string) string {
	key := strings.ToLower(strings.TrimSpace(botID))
	if _, ok := t.Routes[key]; ok {
		return ""
	}
	for _, u := range t.Unreachable {
		if u.BotID != "" && strings.EqualFold(u.BotID, key) {
			return u.Reason
		}
	}
	return "no executor lists this bot"
}
