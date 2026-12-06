// Package dispatch owns the daemon's message state machine and its outbox.
//
// The Durable Object is the authority for message state; the daemon keeps just
// enough local state to keep three promises:
//
//  1. a dispatch frame is never turned into two Orca messages (deduplication
//     survives a restart, because the outbox is a file);
//  2. an irreversible send whose result is unknown is recorded as `unknown`
//     and never retried automatically;
//  3. a reply is only accepted for a recipient the daemon itself dispatched to
//     (Local MCP `send_message(reply_to)` is checked against these records);
//  4. a dispatch frame whose `expires_at` has passed never starts a new attempt
//     (it is nacked with `dispatch_expired`, unless the outbox already holds the
//     delivery, in which case only the ack is repeated).
package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/device"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// State is a local message state. It is a subset of the Worker's states plus
// `unknown`, which the daemon owns because only it sees the CLI's fate.
type State string

// Local states.
const (
	StateReceived      State = "received"
	StateSending       State = "sending"
	StateDelivered     State = "delivered"
	StateUnknown       State = "unknown"
	StateFailed        State = "failed"
	StateReplyReceived State = "reply_received"
)

// transitions is the only allowed state graph.
var transitions = map[State][]State{
	StateReceived: {StateSending, StateFailed},
	StateSending:  {StateDelivered, StateUnknown, StateFailed},
	// A retry needs an explicit dispatch frame from the Worker (failed ->
	// sending); nothing is retried on a timer.
	StateFailed: {StateSending, StateReplyReceived},
	// A reply is evidence that the message did arrive, so it may resolve an
	// unknown outcome. It never causes a resend.
	StateUnknown: {StateReplyReceived},
	// Delivered also goes to unknown: the router can report that it has no row
	// for a message the daemon already delivered (protocol/README, id の解決).
	// The Bot may still have it, so unknown (not failed) is the honest state,
	// and a later reply can still resolve it.
	StateDelivered:     {StateReplyReceived, StateUnknown},
	StateReplyReceived: {},
}

// Errors returned by the engine.
var (
	ErrUnknownState      = errors.New("unknown state")
	ErrIllegalTransition = errors.New("illegal state transition")
	ErrUnknownReplyTo    = errors.New("reply_to does not match any dispatched message")
	ErrEmptyContent      = errors.New("content is empty")
)

// CanTransition reports whether from -> to is allowed.
func CanTransition(from, to State) bool {
	for _, allowed := range transitions[from] {
		if allowed == to {
			return true
		}
	}
	return false
}

// Transition moves a record to next or fails without changing it.
func Transition(rec *Record, next State, now time.Time) error {
	if _, ok := transitions[rec.State]; !ok {
		return fmt.Errorf("%w: %q", ErrUnknownState, rec.State)
	}
	if !CanTransition(rec.State, next) {
		return fmt.Errorf("%w: %s -> %s", ErrIllegalTransition, rec.State, next)
	}
	rec.State = next
	rec.UpdatedAt = now
	return nil
}

// Reply is a bot's answer, accepted only for a dispatched message. One request
// gets as many answers as the bot sends (a reply, progress, an error); the
// router keeps each of them as its own message.
//
// Via records the path the answer came in on (`mcp_tool` or `mailbox`): the
// same answer seen on both paths is stored once (see RecordSourceReply).
type Reply struct {
	OrcaMessageID string    `json:"orca_message_id,omitempty"`
	Body          string    `json:"body"`
	FromHandle    string    `json:"from_handle,omitempty"`
	Kind          string    `json:"kind,omitempty"`
	Via           string    `json:"via,omitempty"`
	ReceivedAt    time.Time `json:"received_at"`
}

// Reply paths, stored in Reply.Via.
const (
	ViaMCPTool = "mcp_tool"
	ViaMailbox = "mailbox"
)

// SendRequest is one outbound message as the state machine knows it: the relay
// ids and the text. How it reaches the bot (Orca CLI arguments, sender handle,
// server host) is the DeliveryPort's business (see internal/relay).
type SendRequest struct {
	MessageID string
	BotID     string
	BotName   string
	Subject   string
	Body      string
}

// SendResult is the receipt of an accepted send. Receipt is the sending side's
// own id for the message (Orca's messageId), opaque to the state machine.
type SendResult struct {
	Receipt string
}

// Record is one outbound message and everything the daemon knows about it.
//
// The three ids are kept together so a replay can be recognised:
//
//	IdempotencyKey (Worker's key, defaults to MessageID)
//	  -> MessageID (the Worker's message id, the record key)
//	  -> OrcaMessageID / RequestID (what Orca returns and echoes on the reply)
type Record struct {
	MessageID      string    `json:"message_id"`
	IdempotencyKey string    `json:"idempotency_key,omitempty"`
	BotID          string    `json:"bot_id,omitempty"`
	BotName        string    `json:"bot_name,omitempty"`
	Subject        string    `json:"subject,omitempty"`
	Body           string    `json:"body,omitempty"`
	ReplyTo        string    `json:"reply_to,omitempty"`
	State          State     `json:"state"`
	Attempts       int       `json:"attempts"`
	OrcaMessageID  string    `json:"orca_message_id,omitempty"`
	RequestID      string    `json:"request_id,omitempty"`
	Replies        []Reply   `json:"replies,omitempty"`
	LastError      string    `json:"last_error,omitempty"`
	LastCode       string    `json:"last_code,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Key returns the correlation key Orca echoes on the reply.
func (r *Record) Key() string {
	if r.RequestID != "" {
		return r.RequestID
	}
	return r.MessageID
}

// Clone copies the record so callers cannot mutate stored state by accident.
func (r *Record) Clone() *Record {
	if r == nil {
		return nil
	}
	out := *r
	if len(r.Replies) > 0 {
		out.Replies = append([]Reply(nil), r.Replies...)
	}
	return &out
}

// Outcome is what the engine produced for one dispatch frame.
type Outcome struct {
	// Frame is the protocol frame to send back (wire.Ack or wire.Nack), or
	// nil when the frame was ignored.
	Frame any
	// Ack and Nack are typed views of Frame.
	Ack  *wire.Ack
	Nack *wire.Nack
	// Abort is set when the daemon-stage ack could not be written (usually
	// the socket is gone). The Orca CLI was not run and nothing else may be
	// sent for this dispatch: delivering without being able to report the
	// result would leave the Worker's row unanswered anyway. The outbox was
	// not changed, so a later dispatch frame can try again.
	Abort error
	// DryRunArgs is set instead of sending when the engine is in dry-run mode.
	DryRunArgs []string
	// Record is the stored record after handling.
	Record *Record
	// Duplicate reports that this frame was already delivered and only the
	// ack was repeated.
	Duplicate bool
	// Err is a local persistence problem. It does not change the frame: an
	// ack means Orca accepted the message even if the outbox could not be
	// written.
	Err error
}

// Engine handles dispatch frames and accepted replies.
type Engine struct {
	// Resolve re-reads `orca bot list` and pins the target (never a cached
	// name). Required.
	Resolve func(ctx context.Context, botID, botName string) (orca.Bot, error)
	// Send invokes the DeliveryPort (relay.DeliveryPort): the adapter behind it
	// runs `orca orchestration send` and classifies the outcome.
	Send func(ctx context.Context, req SendRequest) (SendResult, error)
	// Store is the outbox. Required.
	Store Store
	// SelfBotID is this device's own bot UUID.
	SelfBotID string
	// SendType is `orca orchestration send --type`, echoed by dry-run so the
	// planned argv matches what a real attempt would use. Empty means the
	// adapter default ("question").
	SendType string
	// DryRun plans the call without running the CLI and without persisting.
	DryRun bool
	// ReplyHint appends the reply contract to the outgoing body. It is how a
	// bot learns the `reply_to` value for the Local MCP tool. Nil disables it.
	ReplyHint func(rec *Record) string
	// OnReceived sends the daemon-stage ack. It runs at the start of every
	// attempt, before the Orca CLI is invoked, and its error aborts the
	// attempt (see Outcome.Abort). Nil disables it, as does DryRun.
	OnReceived func(rec *Record) error
	// Now is injectable for tests.
	Now func() time.Time
}

func (e *Engine) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

// HandleDispatch validates one `dispatch` frame, resolves the recipient anew,
// sends it through Orca and returns the frame to answer with.
func (e *Engine) HandleDispatch(ctx context.Context, frame wire.Inbound) Outcome {
	if frame.Type != wire.TypeDispatch {
		return Outcome{}
	}
	if e.Store == nil {
		return nackOutcome("", "daemon has no outbox", "internal_error")
	}
	msg := wire.Message{}
	if frame.Message != nil {
		msg = *frame.Message
	}
	messageID := strings.TrimSpace(msg.MessageID)
	if messageID == "" {
		return nackOutcome("", "frame has no message_id", "invalid_frame")
	}

	now := e.now()
	deadline, expiryErr := parseDispatchExpiry(frame.ExpiresAt)
	if expiryErr != nil {
		return nackOutcome(messageID, expiryErr.Error(), "invalid_frame")
	}
	// A frame past its deadline may not start a new attempt. It may still be
	// acked when the outbox already holds the delivery: the deadline bounds
	// attempts, and reporting what already happened is not an attempt.
	expired := !now.Before(deadline)

	if existing, ok := e.Store.Get(messageID); ok {
		switch existing.State {
		case StateDelivered, StateReplyReceived:
			// Already sent: repeat the ack so the Worker can move on. This is
			// the duplicate-prevention path and it survives a restart.
			if err := e.received(existing); err != nil {
				return Outcome{Record: existing, Abort: err}
			}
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
			if err := Transition(existing, StateSending, now); err != nil {
				return nackOutcome(messageID, err.Error(), "illegal_transition")
			}
			return e.send(ctx, existing, now)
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
	return e.send(ctx, rec, now)
}

func (e *Engine) send(ctx context.Context, rec *Record, now time.Time) Outcome {
	if err := e.received(rec); err != nil {
		return Outcome{Record: rec, Abort: err}
	}
	if strings.TrimSpace(rec.Body) == "" {
		rec.State = StateFailed
		rec.LastCode = "empty_body"
		rec.LastError = "the message has no body"
		rec.UpdatedAt = now
		return e.persistNack(rec, "the message has no body", "empty_body")
	}

	bot, err := e.Resolve(ctx, rec.BotID, rec.BotName)
	if err != nil {
		// Nothing was sent: the record goes back to failed so a later frame
		// with a corrected recipient (or the bot reappearing) can retry.
		rec.State = StateFailed
		rec.LastCode = resolveCode(err)
		rec.LastError = err.Error()
		rec.UpdatedAt = now
		return e.persistNack(rec, err.Error(), resolveCode(err))
	}
	rec.BotID = bot.ID
	rec.BotName = bot.Name

	body := rec.Body
	if hint := e.replyHint(rec); hint != "" && !strings.Contains(body, hint) {
		body = strings.TrimRight(body, "\n") + "\n\n" + hint
	}
	req := SendRequest{MessageID: rec.MessageID, BotID: bot.ID, BotName: bot.Name, Subject: rec.Subject, Body: body}
	if strings.TrimSpace(req.Subject) == "" {
		req.Subject = "Agent Relay: " + rec.MessageID
	}
	if e.DryRun {
		return Outcome{
			Record:     rec,
			DryRunArgs: dryRunArgs(bot.ID, req.Subject, e.SelfBotID, e.SendType),
		}
	}

	rec.Attempts++
	result, sendErr := e.Send(ctx, req)
	switch orca.OutcomeOf(sendErr) {
	case orca.OutcomeDelivered:
		rec.OrcaMessageID = result.Receipt
		rec.RequestID = result.Receipt
		rec.LastCode = ""
		rec.LastError = ""
		if err := Transition(rec, StateDelivered, now); err != nil {
			return nackOutcome(rec.MessageID, err.Error(), "illegal_transition")
		}
		ack := wire.NewAck(rec.MessageID, rec.OrcaMessageID)
		out := Outcome{Frame: ack, Ack: &ack, Record: rec}
		out.Err = e.persist(rec)
		return out

	case orca.OutcomeUnknown:
		// The CLI may or may not have delivered. Record it, refuse automatic
		// retries, and let later evidence (a reply) resolve it.
		rec.State = StateUnknown
		rec.LastCode = codeOf(sendErr)
		rec.LastError = errText(sendErr)
		rec.UpdatedAt = now
		return e.persistNack(rec, errText(sendErr), "unknown_outcome")

	default: // refused: Orca stated that it did not accept the message
		rec.State = StateFailed
		rec.LastCode = codeOf(sendErr)
		rec.LastError = errText(sendErr)
		rec.UpdatedAt = now
		return e.persistNack(rec, errText(sendErr), rec.LastCode)
	}
}

// received sends the daemon-stage ack: the dispatch is in hand and the CLI is
// about to run. It must happen before the CLI (which can take minutes), and a
// failure here stops the attempt instead of sending a message whose result
// could not be reported.
func (e *Engine) received(rec *Record) error {
	if e.DryRun || e.OnReceived == nil {
		return nil
	}
	if err := e.OnReceived(rec); err != nil {
		return fmt.Errorf("daemon ack for %s: %w", rec.MessageID, err)
	}
	return nil
}

func (e *Engine) replyHint(rec *Record) string {
	if e.ReplyHint == nil {
		return ""
	}
	return e.ReplyHint(rec)
}

// ReplyOutcome is the result of accepting a bot reply.
type ReplyOutcome struct {
	Record *Record
	// Reply is the answer that was just recorded; the zero value when the call
	// repeated an answer that was already there.
	Reply Reply
	// Duplicate reports that this exact answer was already recorded.
	Duplicate bool
}

// Frame is the wire form of the newly recorded answer (the router stores it as
// its own message). ok is false for a duplicate: nothing new to report.
//
// request_id is the relay message id (MessageID), never Orca's. The Worker only
// knows relay ids; the Orca message id is daemon-local correlation data and
// travels in orca_message_id. Record.Key() must not be used here: it prefers
// RequestID, which is Orca's id.
func (o ReplyOutcome) Frame() (wire.Reply, bool) {
	if o.Duplicate || o.Record == nil || strings.TrimSpace(o.Record.MessageID) == "" {
		return wire.Reply{}, false
	}
	return wire.NewReply(o.Record.MessageID, o.Reply.OrcaMessageID, replyKind(o.Reply.Kind), o.Reply.Body, o.Reply.FromHandle), true
}

// RelayIDFor resolves an id a bot or Orca mail may carry to the relay message
// id the Worker knows. Accepted tokens are the relay id itself, Orca's message
// id (what `orca orchestration send` returned and the mailbox echoes), and the
// idempotency key. The second result is false when this daemon never dispatched
// the message: nothing is sent for such a reply, only counted in the log.
func (e *Engine) RelayIDFor(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if token == "" || e.Store == nil {
		return "", false
	}
	rec, ok := e.Store.FindByReplyTo(token)
	if !ok || strings.TrimSpace(rec.MessageID) == "" {
		return "", false
	}
	return rec.MessageID, true
}

// replyKind keeps the wire enum honest: an unlabelled answer is a `reply`.
func replyKind(kind string) string {
	if strings.TrimSpace(kind) == "" {
		return wire.ReplyKindReply
	}
	return kind
}

// RecordReply accepts `send_message(reply_to=..., content=...)` from a bot.
// reply_to may be the relay id, Orca's message id, or the idempotency key (the
// outbox resolves it); the frame that goes to the Worker always carries the
// relay id (ReplyOutcome.Frame). A reply_to that the daemon never dispatched to
// is refused.
//
// The same call may be made again (an MCP retry) and must not create a second
// answer; a different body is a new answer, not an overwrite.
func (e *Engine) RecordReply(ctx context.Context, replyTo, content, kind string) (ReplyOutcome, error) {
	return e.RecordSourceReply(ctx, SourceReply{ReplyTo: replyTo, Body: content, Kind: kind, Via: ViaMCPTool})
}

// SourceReply is one answer as a reply source reported it.
type SourceReply struct {
	// ReplyTo is the token the answer carries (relay id, Orca id or
	// idempotency key); the outbox resolves it.
	ReplyTo string
	Body    string
	Kind    string
	// Ref is the source's own id for the answer (the mailbox mail id). It tells
	// a repeat of the same answer apart from a second answer with the same text.
	// Empty when the source has no id of its own (the Local MCP tool).
	Ref        string
	FromHandle string
	// Via is ViaMCPTool or ViaMailbox; it is recorded on the answer.
	Via string
}

// RecordSourceReply accepts one answer from any reply source. An exact repeat on
// the same source is a duplicate (no second frame); the same answer seen on the
// other path (the tool and the mailbox) is folded into the answer already
// stored, so a bot that answers both ways still produces one message.
func (e *Engine) RecordSourceReply(ctx context.Context, in SourceReply) (ReplyOutcome, error) {
	replyTo := strings.TrimSpace(in.ReplyTo)
	if replyTo == "" {
		return ReplyOutcome{}, ErrUnknownReplyTo
	}
	if e.Store == nil {
		return ReplyOutcome{}, errors.New("daemon has no outbox")
	}
	body := strings.TrimSpace(in.Body)
	if body == "" {
		return ReplyOutcome{}, ErrEmptyContent
	}
	rec, ok := e.Store.FindByReplyTo(replyTo)
	if !ok {
		return ReplyOutcome{}, fmt.Errorf("%w: %q", ErrUnknownReplyTo, replyTo)
	}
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
	return e.recordReply(rec, &Reply{
		OrcaMessageID: in.Ref,
		FromHandle:    in.FromHandle,
		Kind:          replyKind(in.Kind),
		Via:           via,
		ReceivedAt:    e.now(),
	}, body)
}

// recordReply appends one answer to a record and moves the request to
// reply_received on the first one. Later answers leave the state alone: they
// are extra messages, not a state change.
func (e *Engine) recordReply(rec *Record, reply *Reply, content string) (ReplyOutcome, error) {
	now := e.now()
	if reply.ReceivedAt.IsZero() {
		reply.ReceivedAt = now
	}
	reply.Body = content
	reply.Kind = replyKind(reply.Kind)
	if rec.State != StateReplyReceived {
		if err := Transition(rec, StateReplyReceived, now); err != nil {
			return ReplyOutcome{}, err
		}
	}
	rec.Replies = append(rec.Replies, *reply)
	rec.UpdatedAt = now
	if err := e.Store.Put(rec); err != nil {
		return ReplyOutcome{Record: rec}, fmt.Errorf("outbox: %w", err)
	}
	return ReplyOutcome{Record: rec, Reply: *reply}, nil
}

// PollableRecords lists the requests the Orca mailbox may still answer: the
// delivered ones and the ones already answered (a second answer is a new
// message, so an answered request is still polled).
func (e *Engine) PollableRecords() []*Record {
	if e.Store == nil {
		return nil
	}
	var out []*Record
	for _, rec := range e.Store.List() {
		if rec.State == StateDelivered || rec.State == StateReplyReceived {
			out = append(out, rec)
		}
	}
	return out
}

func (e *Engine) persist(rec *Record) error {
	if err := e.Store.Put(rec); err != nil {
		return fmt.Errorf("outbox: %w", err)
	}
	return nil
}

func (e *Engine) persistNack(rec *Record, reason, code string) Outcome {
	n := wire.NewNack(rec.MessageID, reason, code)
	out := Outcome{Frame: n, Nack: &n, Record: rec}
	out.Err = e.persist(rec)
	return out
}

func nackOutcome(messageID, reason, code string) Outcome {
	n := wire.NewNack(messageID, reason, code)
	return Outcome{Frame: n, Nack: &n}
}

// parseDispatchExpiry reads the frame-level deadline. A dispatch frame without
// a readable expires_at is refused: the Worker always sends one
// (protocol/schema/dispatch.json), and treating a missing deadline as "no
// deadline" would silently drop the guarantee that an expired frame never
// starts an attempt. No backward compatibility is kept; nothing is deployed.
func parseDispatchExpiry(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, errors.New("dispatch frame has no expires_at")
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("dispatch frame has an unreadable expires_at %q", raw)
	}
	return parsed, nil
}

// expiredOutcome refuses to start an attempt for a frame whose deadline has
// passed. Nothing runs and nothing is written; the Worker classifies the nack
// code (protocol/README).
func expiredOutcome(messageID string, now, deadline time.Time) Outcome {
	reason := fmt.Sprintf("dispatch expired at %s (received %s); no attempt was started",
		deadline.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	return nackOutcome(messageID, reason, "dispatch_expired")
}

func dryRunArgs(botID, subject, selfBotID, sendType string) []string {
	if strings.TrimSpace(sendType) == "" {
		sendType = "question"
	}
	args := []string{"orchestration", "send", "--to", "bot:" + botID, "--type", sendType, "--subject", subject, "--body-file", "-", "--json"}
	if selfBotID != "" && strings.EqualFold(selfBotID, botID) {
		args = append(args, "--chat", "new")
	}
	return args
}

func resolveCode(err error) string {
	switch {
	case errors.Is(err, device.ErrBotNotFound):
		return "bot_not_found"
	case errors.Is(err, device.ErrAmbiguousBot):
		return "ambiguous_bot"
	case errors.Is(err, device.ErrMissingTarget):
		return "missing_target"
	default:
		return "bot_list_failed"
	}
}

func codeOf(err error) string {
	var sendErr *orca.SendError
	if errors.As(err, &sendErr) && sendErr.Code != "" {
		return sendErr.Code
	}
	return "send_failed"
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
