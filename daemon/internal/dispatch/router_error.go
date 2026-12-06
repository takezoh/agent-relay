package dispatch

import (
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/wire"
)

// RouterErrorResult is what HandleRouterError understood from one `error`
// frame (protocol/schema/error.json).
type RouterErrorResult struct {
	// ID is the id the frame named, if it named one (the error `message`).
	ID string
	// Record is the outbox record the id resolved to. Nil when the id matched
	// nothing this daemon dispatched.
	Record *Record
	// MarkedUnknown is true when this error moved the delivery to unknown.
	MarkedUnknown bool
}

// HandleRouterError acts on a router `error` frame instead of dropping it.
//
// The error frame carries only a code and a human-readable message; for
// `unknown_message` the message is the id of the frame the router could not
// use. The daemon sends relay ids only (Orca's ids are resolved before
// sending), so that id names a local record through the outbox.
//
// A rejected reply does not make an already delivered request uncertain: the
// reply is written to the outbox before its frame goes out, so the request is
// already `reply_received` and keeps that state. For a delivery the router says
// it does not have, `unknown` is the honest local state: the Bot may still have
// the message, and nothing is retried automatically. Later replies can still
// resolve it (unknown -> reply_received).
func (e *Engine) HandleRouterError(frame wire.Inbound) (RouterErrorResult, error) {
	result := RouterErrorResult{ID: strings.TrimSpace(frame.MessageText)}
	if frame.Type != wire.TypeError || result.ID == "" || e.Store == nil {
		return result, nil
	}
	rec, ok := e.Store.FindByReplyTo(result.ID)
	if !ok {
		return result, nil
	}
	result.Record = rec
	switch rec.State {
	case StateReplyReceived:
		// The error is about a reply frame; the delivery itself is settled.
		return result, nil
	case StateUnknown, StateFailed:
		// The delivery already has a terminal local outcome; only log it.
		return result, nil
	case StateReceived:
		// Nothing was sent yet, so there is no delivery to downgrade.
		return result, nil
	}

	now := e.now()
	if err := Transition(rec, StateUnknown, now); err != nil {
		return result, err
	}
	rec.LastCode = frame.Code
	rec.LastError = "router error: " + result.ID
	rec.UpdatedAt = now
	result.MarkedUnknown = true
	result.Record = rec
	if err := e.Store.Put(rec); err != nil {
		return result, err
	}
	return result, nil
}
