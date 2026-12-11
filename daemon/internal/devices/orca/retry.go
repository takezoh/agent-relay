package orca

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// RetryRequestID is the `--retry-request` value for one send: a UUID derived
// from the caller's idempotency key and the Orca server the send goes to.
//
// Orca keys a send by this id. A first send with it runs normally and records
// the outcome; a later send with the same id (from the same caller identity)
// replays that outcome and delivers nothing new, and a send that failed leaves
// no record, so it runs again. That is what makes a resend after an unknown
// outcome (a CLI timeout, a lost acknowledgement) safe. Orca 1.4.300 only
// accepts a UUID here (orchestration-retry-request-id.js).
//
// The server is part of the id on purpose: an attempt refused on one server
// and retried with `--on <other>` is a different send, and must not be keyed
// like the first one.
func RetryRequestID(idempotencyKey, server string) string {
	sum := sha256.Sum256([]byte("agent-relay/orca-send\x00" + strings.TrimSpace(idempotencyKey) + "\x00" + strings.TrimSpace(server)))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x50 // version 5 (name-based)
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
