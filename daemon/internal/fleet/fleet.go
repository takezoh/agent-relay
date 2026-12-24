package fleet

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// Target is one executor: the name the operator gave it and the adapter that
// runs the Orca CLI there (its Runner carries the hops, see orca.HopRunner).
type Target struct {
	Name string
	Cli  *orca.OrcaCliAdapter
	// ToolHost is the host the bots of this executor use to reach the Local MCP
	// server (loopback for this computer, the sandbox name for a VM). It is
	// required, so a registration never falls back to a guessed address.
	ToolHost string
	// ToolRelayd, when set, is relayd's path where this executor's bots run:
	// they get the tool as `<ToolRelayd> mcp-stdio --url <endpoint>` instead of
	// the endpoint itself (orca.StdioToolSource).
	ToolRelayd string
}

// Fleet is the side-effect layer. It implements host.OrcaPort, so the engine
// and the resolver use it exactly as they use one CLI.
type Fleet struct {
	targets []Target
	log     func(format string, args ...any)

	mu       sync.Mutex
	table    Table
	hasTable bool
}

// New builds a Fleet. Target names must be unique and non-empty, and every
// adapter must be set.
func New(targets []Target, log func(string, ...any)) (*Fleet, error) {
	if len(targets) == 0 {
		return nil, errors.New("fleet: at least one executor is required")
	}
	seen := map[string]bool{}
	for _, t := range targets {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return nil, errors.New("fleet: an executor has no name")
		}
		if seen[name] {
			return nil, fmt.Errorf("fleet: executor %q is defined twice", name)
		}
		if t.Cli == nil {
			return nil, fmt.Errorf("fleet: executor %q has no Orca adapter", name)
		}
		if strings.TrimSpace(t.ToolHost) == "" {
			return nil, fmt.Errorf("fleet: executor %q has no tool host", name)
		}
		seen[name] = true
	}
	if log == nil {
		log = func(string, ...any) {}
	}
	return &Fleet{targets: targets, log: log}, nil
}

// Refresh reads every executor's bot list in parallel and plans the routes. An
// executor that fails is reported as unreachable; the table is still built from
// the others. The error is non-nil only when no executor answered.
func (f *Fleet) Refresh(ctx context.Context) (Table, error) {
	listings := make([]Listing, len(f.targets))
	var wg sync.WaitGroup
	for i, t := range f.targets {
		wg.Add(1)
		go func(i int, t Target) {
			defer wg.Done()
			bots, err := t.Cli.BotList(ctx)
			listings[i] = Listing{Target: t.Name, Bots: bots, Err: err}
		}(i, t)
	}
	wg.Wait()

	// An executor whose Orca is not running holds no Bots. That is an answer, not a
	// fault: it counts as answered and is logged as information, not as an error.
	for i, l := range listings {
		if errors.Is(l.Err, orca.ErrRuntimeUnavailable) {
			f.log("info: executor %s: no Orca is running there, so it holds no Bots (%v)", l.Target, l.Err)
			listings[i] = Listing{Target: l.Target}
		}
	}

	table := Plan(listings)
	f.mu.Lock()
	f.table, f.hasTable = table, true
	f.mu.Unlock()

	for _, u := range table.Unreachable {
		if u.BotID != "" {
			f.log("bot %s (%s) cannot be sent to: %s", u.BotName, u.BotID, u.Reason)
		} else {
			f.log("error: executor %s: %s", u.Target, u.Reason)
		}
	}

	var errs []error
	answered := 0
	for _, l := range listings {
		if l.Err != nil {
			errs = append(errs, fmt.Errorf("executor %s: %w", l.Target, l.Err))
		} else {
			answered++
		}
	}
	if answered == 0 {
		return table, errors.Join(errs...)
	}
	return table, nil
}

// BotList implements host.OrcaPort: the routed bots from a fresh read of every
// executor.
func (f *Fleet) BotList(ctx context.Context) ([]orca.Bot, error) {
	table, err := f.Refresh(ctx)
	if err != nil {
		return nil, err
	}
	return table.Bots(), nil
}

// SendDetailed implements host.OrcaPort. The send goes through the executor
// that holds the bot directly, with the adapter's DirectOnly rule: no `--on`.
// The route comes from the last read; a bot missing from it triggers one re-read.
func (f *Fleet) SendDetailed(ctx context.Context, req orca.SendRequest) (orca.SendResult, error) {
	target, _, err := f.targetForBot(ctx, req.BotUUID)
	if err != nil {
		return orca.SendResult{}, err
	}
	return target.Cli.SendDetailed(ctx, req)
}

// ItemList reads one bot's items through the executor that holds it directly.
func (f *Fleet) ItemList(ctx context.Context, bot orca.Bot, statuses []string, limit int) (orca.ItemPage, error) {
	target, route, err := f.targetForBot(ctx, bot.ID)
	if err != nil {
		return orca.ItemPage{}, err
	}
	return target.Cli.ItemList(ctx, route.Bot, statuses, limit)
}

// ItemShow reads one item through the executor that holds the bot directly.
func (f *Fleet) ItemShow(ctx context.Context, bot orca.Bot, number int, after string) (orca.ItemDetail, error) {
	target, route, err := f.targetForBot(ctx, bot.ID)
	if err != nil {
		return orca.ItemDetail{}, err
	}
	return target.Cli.ItemShow(ctx, route.Bot, number, after)
}

// WorkerShow reads one worker through the executor that holds the bot directly.
func (f *Fleet) WorkerShow(ctx context.Context, bot orca.Bot, dispatch string) (orca.Worker, error) {
	target, route, err := f.targetForBot(ctx, bot.ID)
	if err != nil {
		return orca.Worker{}, err
	}
	return target.Cli.WorkerShow(ctx, route.Bot, dispatch)
}

// targetForBot resolves the executor holding botID from the last table, with
// one refresh when the bot is missing.
func (f *Fleet) targetForBot(ctx context.Context, botID string) (*Target, Route, error) {
	route, ok := f.route(botID)
	if !ok {
		if _, err := f.Refresh(ctx); err != nil {
			return nil, Route{}, &orca.SendError{
				Outcome: orca.OutcomeRefused, Reason: orca.ReasonNotFound, Code: "no_direct_route",
				Message: "no executor could be read to find the bot: " + err.Error(),
				Err:     err,
			}
		}
		route, ok = f.route(botID)
	}
	if !ok {
		f.mu.Lock()
		reason := f.table.ReasonFor(botID)
		f.mu.Unlock()
		return nil, Route{}, &orca.SendError{
			Outcome: orca.OutcomeRefused, Reason: orca.ReasonNotFound, Code: "no_direct_route",
			Message: reason,
		}
	}
	target := f.targetOf(route.Target)
	if target == nil {
		return nil, Route{}, fmt.Errorf("fleet: executor %s vanished", route.Target)
	}
	return target, route, nil
}

// EnsureTool registers the Local MCP tool with one bot through the executor that
// holds it. urlFor gives the endpoint for a host name, and the bot's executor
// decides which host its bot uses (Target.ToolHost). The bot must be in the
// current table, which a Refresh (start-up, hello, agents_refresh) always leaves
// behind.
func (f *Fleet) EnsureTool(ctx context.Context, bot orca.Bot, urlFor func(host string) string) error {
	route, ok := f.route(bot.ID)
	if !ok {
		f.mu.Lock()
		reason := f.table.ReasonFor(bot.ID)
		f.mu.Unlock()
		return fmt.Errorf("%s is not sendable, so the tool cannot be registered: %s", bot.Name, reason)
	}
	target := f.targetOf(route.Target)
	if target == nil {
		return fmt.Errorf("fleet: executor %s vanished", route.Target)
	}
	return target.Cli.EnsureTool(ctx, bot.Name, toolSource(*target, urlFor(target.ToolHost)))
}

// toolSource is what a bot of target is given: the endpoint, or the stdio relay
// command around it. An empty endpoint stays empty, so EnsureTool refuses it.
func toolSource(target Target, endpoint string) string {
	if target.ToolRelayd == "" || endpoint == "" {
		return endpoint
	}
	return orca.StdioToolSource(target.ToolRelayd, endpoint)
}

// Table returns the last routing decision (empty before the first Refresh).
func (f *Fleet) Table() (Table, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.table, f.hasTable
}

func (f *Fleet) route(botID string) (Route, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.table.Routes[strings.ToLower(strings.TrimSpace(botID))]
	return r, ok
}

func (f *Fleet) targetOf(name string) *Target {
	for i := range f.targets {
		if f.targets[i].Name == name {
			return &f.targets[i]
		}
	}
	return nil
}
