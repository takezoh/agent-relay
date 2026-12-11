package main

import (
	"context"
	"strings"
	"sync"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// toolRegistrar decides which bots the daemon declares as Agents, and makes
// them able to answer: each bot gets its own Local MCP token, and the tool is
// registered with that bot at a URL carrying its token, so a tool call is
// attributed to the bot that made it.
//
// A bot is declared only once its registration succeeded: a bot that cannot
// send through the tool cannot be identified as a sender, so it is not an
// Agent (design Q2). A failed bot is retried at the next snapshot (hello or
// agents_refresh), because a bot that was unreachable once may come back.
//
// Registration is idempotent twice over: a bot already registered by this
// process is skipped, and the adapter compares before it writes (`toolNameTaken`
// counts as registered). Orca loads the tool when a new bot session starts.
type toolRegistrar struct {
	// ensure registers the tool with one bot through the executor that holds
	// it (the fleet, or the local CLI). urlFor gives the bot's endpoint for the
	// host that executor's bots use.
	ensure func(ctx context.Context, bot orca.Bot, urlFor func(host string) string) error
	urlFor func(host, agentID string) (string, bool)
	tokens *localmcp.Tokens
	name   string
	// register false declares every bot without registering anything (the
	// operator configures the tool URLs by hand).
	register bool
	logf     func(format string, args ...any)

	mu      sync.Mutex
	claimed map[string]bool // in flight or registered, by bot id
	done    map[string]bool // registered, by bot id
	warned  bool
}

func newToolRegistrar(ensure func(context.Context, orca.Bot, func(host string) string) error,
	urlFor func(host, agentID string) (string, bool), tokens *localmcp.Tokens, toolName string, register bool,
	logf func(format string, args ...any)) *toolRegistrar {

	if logf == nil {
		logf = func(string, ...any) {}
	}
	if strings.TrimSpace(toolName) == "" {
		toolName = orca.DefaultToolName
	}
	return &toolRegistrar{
		ensure:   ensure,
		urlFor:   urlFor,
		tokens:   tokens,
		name:     toolName,
		register: register,
		logf:     logf,
		claimed:  map[string]bool{},
		done:     map[string]bool{},
	}
}

// Declare returns the Agents to declare for this bot list and makes exactly
// their tokens valid.
func (r *toolRegistrar) Declare(ctx context.Context, bots []orca.Bot) []contract.Agent {
	usable := make([]orca.Bot, 0, len(bots))
	ids := make([]string, 0, len(bots))
	for _, bot := range bots {
		if strings.TrimSpace(bot.Name) == "" || strings.TrimSpace(bot.ID) == "" {
			continue
		}
		usable = append(usable, bot)
		ids = append(ids, bot.ID)
	}
	if err := r.tokens.Ensure(ids); err != nil {
		r.logf("warning: agent tokens could not be saved: %v; no bot is declared until they can", err)
		r.tokens.Admit(nil)
		r.tokens.SetActive(nil)
		return []contract.Agent{}
	}
	// The registration probes the URL (Orca's `bot tools add` sends an MCP
	// initialize first), so every bot of the snapshot must answer the handshake
	// before it is declared; tool calls stay refused until it is.
	r.tokens.Admit(ids)

	var declared []orca.Bot
	if !r.register {
		r.mu.Lock()
		if !r.warned {
			r.warned = true
			r.logf("warning: tool registration is off; every bot is declared and each needs its tool URL configured by hand")
		}
		r.mu.Unlock()
		declared = usable
	} else {
		declared = r.registerAll(ctx, usable)
	}

	active := make([]string, 0, len(declared))
	for _, bot := range declared {
		active = append(active, bot.ID)
	}
	r.tokens.SetActive(active)
	return agents.Agents(declared)
}

func (r *toolRegistrar) registerAll(ctx context.Context, bots []orca.Bot) []orca.Bot {
	var declared []orca.Bot
	var failed []string
	var firstErr error
	for _, bot := range bots {
		if r.isDone(bot.ID) {
			declared = append(declared, bot)
			continue
		}
		if !r.claim(bot.ID) {
			continue // another snapshot is registering it right now
		}
		botID := bot.ID
		err := r.ensure(ctx, bot, func(host string) string {
			url, _ := r.urlFor(host, botID)
			return url
		})
		if err != nil {
			r.release(bot.ID)
			failed = append(failed, bot.Name)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		r.finish(bot.ID)
		declared = append(declared, bot)
		r.logf("tool %s configured for %s (available in new bot sessions)", r.name, bot.Name)
	}
	if len(failed) > 0 {
		r.logf("warning: tool registration failed for %d bot(s) (%s): %v; they are not declared until it succeeds",
			len(failed), strings.Join(failed, ", "), firstErr)
	}
	return declared
}

func (r *toolRegistrar) isDone(botID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.done[botID]
}

func (r *toolRegistrar) claim(botID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.claimed[botID] {
		return false
	}
	r.claimed[botID] = true
	return true
}

func (r *toolRegistrar) release(botID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.claimed, botID)
}

func (r *toolRegistrar) finish(botID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.done[botID] = true
}
