package dispatch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// MailReader is the part of the Orca adapter reply polling needs.
type MailReader interface {
	Check(ctx context.Context, terminal string) ([]orca.Mail, error)
}

// MatchReply finds the first mail whose payload.requestId is requestID
// (design F4/F9).
func MatchReply(mail []orca.Mail, requestID string) (orca.Mail, bool) {
	matches := MatchReplies(mail, requestID)
	if len(matches) == 0 {
		return orca.Mail{}, false
	}
	return matches[0], true
}

// MatchReplies finds every mail that answers requestID. One request may be
// answered more than once (an answer, then progress, then an error), and each
// mail is a separate reply message on the router.
func MatchReplies(mail []orca.Mail, requestID string) []orca.Mail {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil
	}
	var out []orca.Mail
	for _, row := range mail {
		if row.RequestID != "" && row.RequestID == requestID {
			out = append(out, row)
		}
	}
	return out
}

// RecordOrcaReply stores one reply found in the daemon's Orca mailbox.
//
// A mail is identified by its own Orca message id: seeing the same mail again
// on the next poll is a duplicate, while a second mail with the same body is a
// second answer. The record is re-read from the outbox so two mails found in
// one poll accumulate instead of overwriting each other.
func (e *Engine) RecordOrcaReply(ctx context.Context, record *Record, mail orca.Mail) (ReplyOutcome, error) {
	if record == nil {
		return ReplyOutcome{}, ErrUnknownReplyTo
	}
	if e.Store == nil {
		return ReplyOutcome{}, fmt.Errorf("daemon has no outbox")
	}
	body := strings.TrimSpace(mail.Body)
	if body == "" {
		return ReplyOutcome{}, ErrEmptyContent
	}
	latest, ok := e.Store.Get(record.MessageID)
	if !ok {
		return ReplyOutcome{}, fmt.Errorf("%w: %q", ErrUnknownReplyTo, record.MessageID)
	}
	if mail.ID != "" {
		for _, existing := range latest.Replies {
			if existing.OrcaMessageID == mail.ID {
				return ReplyOutcome{Record: latest, Duplicate: true}, nil
			}
		}
	}
	return e.recordReply(latest, &Reply{
		OrcaMessageID: mail.ID,
		FromHandle:    mail.FromHandle,
		Kind:          wire.ReplyKindReply,
		ReceivedAt:    e.now(),
	}, body)
}

// PollReplies reads `orca orchestration check` on an interval, records matches
// for messages this daemon delivered, and reports them to the Worker.
//
// Polling is opt-in: `orca orchestration check --terminal <handle>` only works
// from the process that owns that handle (design F10), so the daemon needs its
// own Orca terminal handle configured.
func PollReplies(ctx context.Context, reader MailReader, engine *Engine, terminal string,
	send func(wire.Reply) error, interval time.Duration, logf func(format string, args ...any)) error {

	if strings.TrimSpace(terminal) == "" {
		return fmt.Errorf("an Orca terminal handle is required for reply polling")
	}
	if interval <= 0 {
		interval = 20 * time.Second
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := pollOnce(ctx, reader, engine, terminal, send, logf); err != nil {
				logf("reply poll: %v", err)
			}
		}
	}
}

func pollOnce(ctx context.Context, reader MailReader, engine *Engine, terminal string,
	send func(wire.Reply) error, logf func(format string, args ...any)) error {

	pollable := engine.PollableRecords()
	if len(pollable) == 0 {
		return nil
	}
	// Only requests the mailbox may still answer. A mail for anything else is
	// not turned into a reply frame.
	allowed := make(map[string]struct{}, len(pollable))
	for _, rec := range pollable {
		allowed[rec.MessageID] = struct{}{}
	}
	mail, err := reader.Check(ctx, terminal)
	if err != nil {
		return err
	}
	unknown := 0
	for _, row := range mail {
		requestID := strings.TrimSpace(row.RequestID)
		if requestID == "" {
			// Not a reply to a relay request (for example a status mail).
			continue
		}
		// Orca echoes its own message id in payload.requestId. Resolve it to the
		// relay id through the outbox before anything goes to the Worker: the
		// Worker only ever sees relay ids (protocol/README, id の解決).
		relayID, ok := engine.RelayIDFor(requestID)
		if !ok {
			unknown++
			continue
		}
		if _, ok := allowed[relayID]; !ok {
			unknown++
			continue
		}
		rec, ok := engine.Store.Get(relayID)
		if !ok {
			unknown++
			continue
		}
		// Every new mail is its own answer. Mail already recorded is skipped by
		// its Orca message id, so a later poll neither repeats a frame nor
		// loses a second answer that arrived since.
		out, err := engine.RecordOrcaReply(ctx, rec, row)
		if err != nil {
			logf("reply for %s: %v", rec.MessageID, err)
			continue
		}
		frame, ok := out.Frame()
		if !ok {
			continue
		}
		if err := send(frame); err != nil {
			logf("reply frame for %s: %v", rec.MessageID, err)
		}
	}
	if unknown > 0 {
		// Non-secret: the count only, never the ids or the bodies.
		logf("unknown reply id: %d mail(s) did not match a delivered message", unknown)
	}
	return nil
}
