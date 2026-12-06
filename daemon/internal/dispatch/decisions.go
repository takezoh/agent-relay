package dispatch

import (
	"errors"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

func planDispatch(msg wire.Message, messageID string, now, deadline time.Time, existing *Record) Outcome {
	// A frame past its deadline may not start a new attempt. It may still be
	// acked when the outbox already holds the delivery: the deadline bounds
	// attempts, and reporting what already happened is not an attempt.
	expired := !now.Before(deadline)

	if existing != nil {
		switch existing.State {
		case StateDelivered, StateReplyReceived:
			// Already sent: repeat the ack so the Worker can move on. This is
			// the duplicate-prevention path and it survives a restart.
			ack := wire.NewAck(messageID, existing.OrcaMessageID)
			return Outcome{Frame: ack, Ack: &ack, Record: existing, Duplicate: true}
		case StateSending:
			return nackOutcome(messageID, "another attempt for this message is in flight", "in_flight")
		case StateUnknown:
			return nackOutcome(messageID, "a previous attempt has an unknown outcome; not resending automatically", "unknown_outcome")
		case StateFailed, StateReceived:
			if expired {
				return expiredOutcome(messageID, now, deadline)
			}
			existing = existing.Clone()
			if err := Transition(existing, StateSending, now); err != nil {
				return nackOutcome(messageID, err.Error(), "illegal_transition")
			}
			return Outcome{Record: existing}
		default:
			return nackOutcome(messageID, "unrecognised record state "+string(existing.State), "unknown_state")
		}
	}

	if expired {
		return expiredOutcome(messageID, now, deadline)
	}

	rec := &Record{
		MessageID:      messageID,
		IdempotencyKey: firstNonEmpty(msg.IdempotencyKey, messageID),
		BotID:          strings.TrimSpace(msg.BotID),
		BotName:        strings.TrimSpace(msg.BotName),
		Subject:        msg.Subject,
		Body:           msg.Body,
		ReplyTo:        msg.ReplyTo,
		State:          StateReceived,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if err := Transition(rec, StateSending, now); err != nil {
		return nackOutcome(messageID, err.Error(), "illegal_transition")
	}
	return Outcome{Record: rec}
}

func finishDispatch(attempt *Record, now time.Time, result SendResult, sendErr error) Outcome {
	rec := attempt.Clone()
	rec.Attempts++
	if sendErr == nil {
		rec.OrcaMessageID = result.Receipt
		rec.RequestID = result.Receipt
		rec.LastCode = ""
		rec.LastError = ""
		if err := Transition(rec, StateDelivered, now); err != nil {
			return nackOutcome(rec.MessageID, err.Error(), "illegal_transition")
		}
		ack := wire.NewAck(rec.MessageID, rec.OrcaMessageID)
		return Outcome{Frame: ack, Ack: &ack, Record: rec}
	}

	rec.LastCode = "send_failed"
	rec.LastError = sendErr.Error()
	var failure *SendFailure
	typedFailure := errors.As(sendErr, &failure)
	if typedFailure && failure.Code != "" {
		rec.LastCode = failure.Code
	}

	next, code := StateFailed, rec.LastCode
	if !typedFailure || failure.Uncertain {
		next, code = StateUnknown, "unknown_outcome"
	}
	if err := Transition(rec, next, now); err != nil {
		return nackOutcome(rec.MessageID, err.Error(), "illegal_transition")
	}
	out := nackOutcome(rec.MessageID, rec.LastError, code)
	out.Record = rec
	return out
}

func acceptReply(rec *Record, in SourceReply, body string, now time.Time) (ReplyOutcome, error) {
	via := in.Via
	if via == "" {
		via = ViaMCPTool
	}
	for _, existing := range rec.Replies {
		if in.Ref != "" && existing.OrcaMessageID == in.Ref {
			return ReplyOutcome{Record: rec, Duplicate: true}, nil
		}
		if existing.Via != via && strings.TrimSpace(existing.Body) == body {
			// The same answer arrived on the other path: one message, not two.
			return ReplyOutcome{Record: rec, Duplicate: true}, nil
		}
		if in.Ref == "" && existing.Via == via && replyKind(existing.Kind) == replyKind(in.Kind) && existing.Body == body {
			return ReplyOutcome{Record: rec, Duplicate: true}, nil
		}
	}
	rec = rec.Clone()
	reply := Reply{
		Body:          body,
		OrcaMessageID: in.Ref,
		FromHandle:    in.FromHandle,
		Kind:          replyKind(in.Kind),
		Via:           via,
		ReceivedAt:    now,
	}
	if rec.State != StateReplyReceived {
		if err := Transition(rec, StateReplyReceived, now); err != nil {
			return ReplyOutcome{}, err
		}
	}
	rec.Replies = append(rec.Replies, reply)
	rec.UpdatedAt = now
	return ReplyOutcome{Record: rec, Reply: reply}, nil
}
