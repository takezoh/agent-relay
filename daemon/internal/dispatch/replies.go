package dispatch

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/takezoh/orca-remote-mcp-muse/daemon/internal/orca"
	"github.com/takezoh/orca-remote-mcp-muse/daemon/internal/protocol"
)

// MailReader is the part of the Orca adapter reply polling needs.
type MailReader interface {
	Check(ctx context.Context, terminal string) ([]orca.Mail, error)
}

// MatchReply finds the mail whose payload.requestId is requestID (design F4/F9).
func MatchReply(mail []orca.Mail, requestID string) (orca.Mail, bool) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return orca.Mail{}, false
	}
	for _, row := range mail {
		if row.RequestID != "" && row.RequestID == requestID {
			return row, true
		}
	}
	return orca.Mail{}, false
}

// RecordOrcaReply stores a reply found in the daemon's Orca mailbox.
func (e *Engine) RecordOrcaReply(ctx context.Context, record *Record, mail orca.Mail) (ReplyOutcome, error) {
	if record == nil {
		return ReplyOutcome{}, ErrUnknownReplyTo
	}
	body := strings.TrimSpace(mail.Body)
	if body == "" {
		return ReplyOutcome{}, ErrEmptyContent
	}
	return e.recordReply(ctx, record.MessageID, &Reply{
		OrcaMessageID: mail.ID,
		Body:          body,
		FromHandle:    mail.FromHandle,
		Kind:          "answer",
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
	send func(protocol.Reply) error, interval time.Duration, logf func(format string, args ...any)) error {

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
	send func(protocol.Reply) error, logf func(format string, args ...any)) error {

	pending := engine.PendingReplies()
	if len(pending) == 0 {
		return nil
	}
	mail, err := reader.Check(ctx, terminal)
	if err != nil {
		return err
	}
	for _, rec := range pending {
		row, ok := MatchReply(mail, rec.Key())
		if !ok {
			continue
		}
		out, err := engine.RecordOrcaReply(ctx, rec, row)
		if err != nil {
			logf("reply for %s: %v", rec.MessageID, err)
			continue
		}
		if out.Duplicate {
			continue
		}
		if err := send(protocol.NewReply(rec.Key(), row.ID, row.Body, row.FromHandle)); err != nil {
			logf("reply frame for %s: %v", rec.MessageID, err)
		}
	}
	return nil
}
