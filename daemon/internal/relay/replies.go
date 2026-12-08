package relay

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// MailboxReplies is the fallback ReplyPort: it reads the daemon's Orca mailbox
// (`orca orchestration check --peek`) and turns every mail that answers a relay
// message into a Reply.
//
// It is opt-in by construction (the loop only gets this port when a terminal
// handle is configured): the mailbox belongs to a terminal, so a closed
// terminal loses answers. The Local MCP tool is the durable path; this one
// exists for bots that cannot hold a tool.
type MailboxReplies struct {
	// Orca is the CLI port (required).
	Orca OrcaPort
	// Terminal is the Orca terminal handle whose mailbox is read (required).
	Terminal string
	// Log receives the one-line terminal-only warning. Nil discards it.
	Log func(format string, args ...any)

	warnOnce sync.Once
}

// Poll implements ReplyPort. A terminal-only warning does not fail the poll: the
// mails that came with it are returned, and the warning is logged once.
func (m *MailboxReplies) Poll(ctx context.Context) ([]Reply, error) {
	terminal := strings.TrimSpace(m.Terminal)
	if terminal == "" {
		return nil, ErrNoMailbox
	}
	mail, err := m.Orca.Check(ctx, terminal)
	if err != nil && !errors.Is(err, orca.ErrTerminalOnlyMailbox) {
		return nil, err
	}
	if errors.Is(err, orca.ErrTerminalOnlyMailbox) {
		m.warnOnce.Do(func() {
			if m.Log != nil {
				m.Log("warning: the Orca mailbox is terminal-only (%s); answers are lost when that terminal closes, so the Local MCP tool is the durable path", terminal)
			}
		})
	}
	out := make([]Reply, 0, len(mail))
	for _, row := range mail {
		token := strings.TrimSpace(row.RequestID)
		if token == "" {
			// Not an answer to a relay message (a status mail, for example).
			continue
		}
		out = append(out, Reply{
			ReplyTo:    token,
			Body:       row.Body,
			Kind:       wire.ReplyKindReply,
			Ref:        row.ID,
			FromHandle: row.FromHandle,
			Via:        ViaMailbox,
		})
	}
	return out, nil
}

// DrainReplies polls every reply port on an interval and records what it finds.
//
// It is the only place that turns a port's Reply into outbox state and a wire
// frame, so both reply paths end up with the same rules: the outbox resolves
// the token to a relay id, an unknown token is counted (never sent), and the
// engine folds a repeat into the answer it already has.
func DrainReplies(ctx context.Context, ports []ReplyPort, engine *dispatch.Engine,
	send func(wire.Reply) error, interval time.Duration, logf func(format string, args ...any)) error {

	if interval <= 0 {
		interval = 20 * time.Second
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if len(ports) == 0 {
		return nil
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			for _, port := range ports {
				if port == nil {
					continue
				}
				if err := PollOnce(ctx, port, engine, send, logf); err != nil {
					logf("reply poll: %v", err)
				}
			}
		}
	}
}

// PollOnce drains one reply port once.
func PollOnce(ctx context.Context, port ReplyPort, engine *dispatch.Engine,
	send func(wire.Reply) error, logf func(format string, args ...any)) error {

	if logf == nil {
		logf = func(string, ...any) {}
	}
	replies, err := port.Poll(ctx)
	if err != nil {
		return err
	}
	if len(replies) == 0 {
		return nil
	}
	// Only requests a reply may still answer. A token for anything else is not
	// turned into a frame.
	allowed := make(map[string]struct{})
	for _, rec := range engine.PollableRecords() {
		allowed[rec.MessageID] = struct{}{}
	}
	unknown := 0
	for _, reply := range replies {
		token := strings.TrimSpace(reply.ReplyTo)
		if token == "" {
			continue
		}
		// Orca and the bot may name a message by Orca's id. Resolve it to the
		// relay id through the outbox before anything goes to the Worker: the
		// Worker only ever sees relay ids (protocol/README, ID resolution).
		relayID, ok := engine.RelayIDFor(token)
		if !ok {
			unknown++
			continue
		}
		if _, ok := allowed[relayID]; !ok {
			unknown++
			continue
		}
		out, err := engine.RecordSourceReply(ctx, dispatch.SourceReply{
			ReplyTo:    relayID,
			Body:       reply.Body,
			Kind:       reply.Kind,
			Ref:        reply.Ref,
			FromHandle: reply.FromHandle,
			Via:        string(reply.Via),
		})
		if err != nil {
			logf("reply for %s: %v", relayID, err)
			continue
		}
		frame, ok := out.Frame()
		if !ok {
			continue
		}
		if send != nil {
			if err := send(frame); err != nil {
				logf("reply frame for %s: %v", relayID, err)
			}
		}
	}
	if unknown > 0 {
		// Non-secret: the count only, never the ids or the bodies.
		logf("unknown reply id: %d mail(s) did not match a delivered message", unknown)
	}
	return nil
}
