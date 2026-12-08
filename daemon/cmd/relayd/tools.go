package main

import (
	"context"
	"strings"
	"sync"

	"github.com/takezoh/agent-relay/adapters/orca"
)

// toolRegistrar registers the daemon's Local MCP tool with every bot it
// discovers. Registration is the daemon's responsibility (design 2.2): the tool
// is how a bot answers without a mailbox, so nobody has to run `orca bot tools
// add` by hand.
//
// It is idempotent twice over: a bot already handled is skipped in memory, and
// `toolNameTaken` (the CLI saying the registration exists) counts as registered.
// This tracks bot configuration. Orca loads the tool when a new bot session starts.
// The same snapshot may arrive from several places (start-up, hello, a
// bots_refresh), so that matters.
type toolRegistrar struct {
	// ensure registers the tool with one bot through the executor that holds it
	// (the fleet, or the local CLI). It compares before it writes. urlFor gives
	// the endpoint for the host that executor's bots use.
	ensure func(ctx context.Context, bot orca.Bot, urlFor func(host string) string) error
	urlFor func(host string) string
	name   string
	logf   func(format string, args ...any)

	mu      sync.Mutex
	claimed map[string]struct{} // in-flight and completed registrations by bot id
}

// newToolRegistrar builds a registrar for one Local MCP endpoint.
func newToolRegistrar(ensure func(context.Context, orca.Bot, func(host string) string) error,
	urlFor func(host string) string, toolName string, logf func(format string, args ...any)) *toolRegistrar {

	if logf == nil {
		logf = func(string, ...any) {}
	}
	if strings.TrimSpace(toolName) == "" {
		toolName = orca.DefaultToolName
	}
	return &toolRegistrar{
		ensure:  ensure,
		urlFor:  urlFor,
		name:    toolName,
		logf:    logf,
		claimed: map[string]struct{}{},
	}
}

// Ensure registers the tool with each bot it has not handled yet. A failure is
// one warning line per batch (the operator can act on it); the next snapshot
// tries again, because a bot that was unreachable once may come back.
func (r *toolRegistrar) Ensure(ctx context.Context, bots []orca.Bot) {
	if r == nil || len(bots) == 0 {
		return
	}
	var failed []string
	var firstErr error
	for _, bot := range bots {
		if strings.TrimSpace(bot.Name) == "" || strings.TrimSpace(bot.ID) == "" {
			continue
		}
		if !r.claim(bot.ID) {
			continue
		}
		if err := r.ensure(ctx, bot, r.urlFor); err != nil {
			r.release(bot.ID)
			failed = append(failed, bot.Name)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		r.logf("tool %s configured for %s (available in new bot sessions)", r.name, bot.Name)
	}
	if len(failed) > 0 {
		r.logf("warning: tool registration failed for %d bot(s) (%s): %v; new sessions can load %s after registration succeeds",
			len(failed), strings.Join(failed, ", "), firstErr, r.name)
	}
}

func (r *toolRegistrar) claim(botID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.claimed[botID]; exists {
		return false
	}
	r.claimed[botID] = struct{}{}
	return true
}

func (r *toolRegistrar) release(botID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.claimed, botID)
}
