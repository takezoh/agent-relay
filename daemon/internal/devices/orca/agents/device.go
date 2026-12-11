// Package agents keeps the bot inventory and resolves recipients.
//
// Orca ids are stable and names are not, so the daemon indexes the last
// `orca bot list --json` snapshot by UUID and re-reads the list at dispatch
// time. Anything that cannot be pinned to exactly one bot is an explicit error;
// the daemon never falls back to a cached name.
package agents

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// Resolution errors. They are distinct so the Worker and the logs can tell a
// deleted bot from an ambiguous name.
var (
	ErrMissingTarget = errors.New("message needs bot_id or bot_name")
	ErrBotNotFound   = errors.New("bot not found on this device")
	ErrAmbiguousBot  = errors.New("several bots share that name")
)

// Bot is re-exported so callers do not need to import orca for inventory work.
type Bot = orca.Bot

// Snapshot is one observation of the inventory: the bots and when the CLI
// finished reading them. A zero ObservedAt means "never observed", and the
// router must not be told a snapshot exists (protocol/README, hello.observed_at).
type Snapshot struct {
	Bots       []orca.Bot
	ObservedAt time.Time
}

// Resolver caches the inventory with a TTL but always re-reads it when a
// message is dispatched.
type Resolver struct {
	// List reads `orca bot list --json`. Required.
	List func(ctx context.Context) ([]orca.Bot, error)
	// TTL bounds how long a snapshot is served without re-reading.
	TTL time.Duration
	// Now is injectable for tests; it defaults to time.Now.
	Now func() time.Time

	mu       sync.Mutex
	bots     []orca.Bot
	fetched  time.Time
	inflight *listCall
}

type listCall struct {
	done chan struct{}
	snap Snapshot
	err  error
}

// New builds a Resolver.
func New(list func(ctx context.Context) ([]orca.Bot, error), ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &Resolver{List: list, TTL: ttl, Now: time.Now}
}

// Snapshot returns the cached inventory, refreshing it when the TTL expired.
// Concurrent callers share one `bot list` invocation. The returned ObservedAt
// is when that list was read, not when this call was made: a cached snapshot
// must not look fresher than it is.
func (r *Resolver) Snapshot(ctx context.Context) (Snapshot, error) {
	r.mu.Lock()
	if r.bots != nil && r.Now().Sub(r.fetched) < r.TTL {
		snap := Snapshot{Bots: r.bots, ObservedAt: r.fetched}
		r.mu.Unlock()
		return snap, nil
	}
	r.mu.Unlock()
	return r.fetchLocked(ctx)
}

// Refresh re-reads the list even if the cached snapshot is still inside the
// TTL. This is the connect-time and on-demand path (`hello`, `bots_refresh`):
// the router records the result as the observation it returns to remote
// callers.
func (r *Resolver) Refresh(ctx context.Context) (Snapshot, error) {
	return r.fetchLocked(ctx)
}

// Cached returns the last successful snapshot without any I/O. When a read
// fails, the daemon still connects with the last inventory it saw (and its
// real ObservedAt) instead of claiming an empty bot list.
func (r *Resolver) Cached() (Snapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bots == nil {
		return Snapshot{}, false
	}
	return Snapshot{Bots: r.bots, ObservedAt: r.fetched}, true
}

// fetchLocked reads the list, sharing one in-flight call with concurrent
// callers.
func (r *Resolver) fetchLocked(ctx context.Context) (Snapshot, error) {
	r.mu.Lock()
	if call := r.inflight; call != nil {
		r.mu.Unlock()
		select {
		case <-call.done:
			return call.snap, call.err
		case <-ctx.Done():
			return Snapshot{}, ctx.Err()
		}
	}
	call := &listCall{done: make(chan struct{})}
	r.inflight = call
	r.mu.Unlock()

	bots, err := r.List(ctx)
	r.mu.Lock()
	r.inflight = nil
	if err == nil {
		r.bots = bots
		r.fetched = r.Now()
	}
	call.snap = Snapshot{Bots: r.bots, ObservedAt: r.fetched}
	call.err = err
	if err != nil {
		call.snap = Snapshot{}
	}
	close(call.done)
	r.mu.Unlock()
	return call.snap, err
}

// Resolve always re-reads the inventory and resolves the target against it.
// This is the dispatch-time path: a cached name is never trusted.
func (r *Resolver) Resolve(ctx context.Context, botID, botName string) (orca.Bot, error) {
	bots, err := r.List(ctx)
	if err != nil {
		return orca.Bot{}, fmt.Errorf("orca bot list: %w", err)
	}
	r.mu.Lock()
	r.bots, r.fetched = bots, r.Now()
	r.mu.Unlock()
	return Resolve(bots, botID, botName)
}

// Resolve picks exactly one bot from bots.
func Resolve(bots []orca.Bot, botID, botName string) (orca.Bot, error) {
	botID = strings.TrimSpace(botID)
	botName = strings.TrimSpace(botName)
	if botID == "" && botName == "" {
		return orca.Bot{}, ErrMissingTarget
	}
	if botID != "" {
		if !orca.IsUUID(botID) {
			return orca.Bot{}, fmt.Errorf("%w: bot_id %q is not a UUID", ErrBotNotFound, botID)
		}
		for _, bot := range bots {
			if strings.EqualFold(bot.ID, botID) {
				return bot, nil
			}
		}
		return orca.Bot{}, fmt.Errorf("%w: no bot %s; it may have been deleted or renamed", ErrBotNotFound, botID)
	}

	var matches []orca.Bot
	for _, bot := range bots {
		if strings.EqualFold(bot.Name, botName) {
			matches = append(matches, bot)
		}
	}
	switch len(matches) {
	case 0:
		return orca.Bot{}, fmt.Errorf("%w: no bot named %s", ErrBotNotFound, botName)
	case 1:
		return matches[0], nil
	default:
		return orca.Bot{}, fmt.Errorf("%w: %d bots are named %s; send bot_id instead", ErrAmbiguousBot, len(matches), botName)
	}
}

// Agents converts bots to the Agents the device declares in hello and
// agents_snapshot: one Agent per bot, keyed by the bot UUID.
func Agents(bots []orca.Bot) []contract.Agent {
	out := make([]contract.Agent, 0, len(bots))
	for _, bot := range bots {
		out = append(out, contract.Agent{
			AgentID:     bot.ID,
			Name:        bot.Name,
			Description: bot.Specialty,
			Paused:      bot.Paused,
		})
	}
	return out
}
