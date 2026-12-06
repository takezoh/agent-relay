// Package wire holds the Go types for the frames exchanged with the Worker's
// Durable Object. It encodes and decodes only; the contract itself (JSON
// Schema and fixtures, shared with the TypeScript parser) lives in
// `protocol/` at the repository root.
//
// Each type below is the Go half of one schema file; the mapping is one to one:
//
//	Hello  <-> protocol/schema/hello.json     (daemon -> router)
//	Ack    <-> protocol/schema/ack.json       (daemon -> router, two stages)
//	Nack   <-> protocol/schema/nack.json      (daemon -> router)
//	Reply  <-> protocol/schema/reply.json     (daemon -> router)
//	Inbound is the union of the router -> daemon frames:
//	           protocol/schema/{welcome,dispatch,ack_recorded,pong,error}.json
//
// The Worker is the authority for message state, so this package never decides
// transitions; it only says what the daemon sends and what it can read.
package wire

import (
	"encoding/json"
	"strings"
)

const (
	// Version is the protocol revision advertised in `hello`. Its single
	// source of truth is the `protocol/version` file; TestVersionMatchesFile
	// keeps the two in step, and hello's schema pins the same value.
	Version = 1

	TypeHello    = "hello"
	TypeDispatch = "dispatch"
	TypeAck      = "ack"
	TypeNack     = "nack"
	TypeReply    = "reply"
	// TypeError is the router's refusal of the last frame (error.json). The
	// daemon does not ignore it: a rejected delivery is not a success.
	TypeError = "error"

	// Discovery frames (C-3): the router asks for a fresh bot list, and the
	// daemon answers with one or with the reason it could not read it.
	TypeBotsRefresh       = "bots_refresh"
	TypeBotsSnapshot      = "bots_snapshot"
	TypeBotsRefreshFailed = "bots_refresh_failed"
)

// Ack stages. `daemon` means the daemon took the dispatch into its outbox;
// `orca` means the Orca CLI returned a messageId for `orchestration send`.
const (
	StageDaemon = "daemon"
	StageOrca   = "orca"
)

// Device describes who is connecting. The Durable Object decides the device id
// from the verified Service Token, not from this label; ClientID here is the
// token's client id so the operator can recognise the connection.
type Device struct {
	ClientID      string `json:"client_id"`
	Name          string `json:"name"`
	Platform      string `json:"platform"`
	DaemonVersion string `json:"daemon_version"`
}

// Bot is one entry of the `orca bot list --json` snapshot.
type Bot struct {
	BotID     string `json:"bot_id"`
	Name      string `json:"name"`
	Specialty string `json:"specialty,omitempty"`
	Paused    bool   `json:"paused,omitempty"`
}

// Hello is sent once per connection, immediately after the socket opens.
//
// ObservedAt is when `orca bot list --json` finished, on the daemon's clock
// (RFC 3339). An empty value claims no observation: the router then keeps the
// bot snapshot and observed_at it already has, so a failed `bot list` does not
// replace a good snapshot with an empty one.
type Hello struct {
	Type       string `json:"type"`
	Protocol   int    `json:"protocol"`
	ObservedAt string `json:"observed_at,omitempty"`
	Device     Device `json:"device"`
	Bots       []Bot  `json:"bots"`
}

// NewHello builds a hello frame with the current protocol version.
func NewHello(device Device, bots []Bot, observedAt string) Hello {
	if bots == nil {
		bots = []Bot{}
	}
	return Hello{Type: TypeHello, Protocol: Version, ObservedAt: observedAt, Device: device, Bots: bots}
}

// BotsRefresh asks the daemon for a fresh inventory (the router sends it for
// `list_bots` with refresh). No fields: one request is one re-read.
type BotsRefresh struct {
	Type string `json:"type"`
}

// NewBotsRefresh builds the request frame.
func NewBotsRefresh() BotsRefresh { return BotsRefresh{Type: TypeBotsRefresh} }

// BotsSnapshot is the answer to BotsRefresh: the inventory and when it was
// read. ObservedAt is the daemon's clock (RFC 3339); the router dates the
// snapshot with it instead of its own receipt time.
type BotsSnapshot struct {
	Type       string `json:"type"`
	ObservedAt string `json:"observed_at"`
	Bots       []Bot  `json:"bots"`
}

// NewBotsSnapshot builds the success frame.
func NewBotsSnapshot(bots []Bot, observedAt string) BotsSnapshot {
	if bots == nil {
		bots = []Bot{}
	}
	return BotsSnapshot{Type: TypeBotsSnapshot, ObservedAt: observedAt, Bots: bots}
}

// BotsRefreshFailed reports that the re-read failed (Orca CLI error or
// timeout). The router keeps the snapshot it has and marks it stale.
type BotsRefreshFailed struct {
	Type   string `json:"type"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// NewBotsRefreshFailed builds the failure frame. Code is the stable
// classification (`bot_list_failed`, `cli_timeout`), Reason is for logs.
func NewBotsRefreshFailed(code, reason string) BotsRefreshFailed {
	return BotsRefreshFailed{Type: TypeBotsRefreshFailed, Code: code, Reason: reason}
}

// Message is the dispatch payload. CreatedAt is carried by the Worker but the
// daemon does not use it; it is declared so the Go type stays one to one with
// protocol/schema/dispatch.json. IdempotencyKey is optional on the wire today
// (the Worker does not send it): when absent the message id stands in for it.
type Message struct {
	MessageID      string `json:"message_id"`
	BotID          string `json:"bot_id,omitempty"`
	BotName        string `json:"bot_name,omitempty"`
	Subject        string `json:"subject,omitempty"`
	Body           string `json:"body"`
	ReplyTo        string `json:"reply_to,omitempty"`
	CreatedAt      string `json:"created_at,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Inbound is the union of frames the Worker can send. Unknown types keep an
// empty payload; the caller decides whether that is an error.
//
// Protocol and ExpiresAt belong to the dispatch frame and sit at frame level,
// next to Attempt (protocol/schema/dispatch.json): Protocol is the revision the
// frame was written with, ExpiresAt the message's deadline.
type Inbound struct {
	Type      string   `json:"type"`
	Protocol  int      `json:"protocol,omitempty"`
	ExpiresAt string   `json:"expires_at,omitempty"`
	Message   *Message `json:"message,omitempty"`
	// MessageText is the `message` of a router error frame, which is a string
	// (the id the router could not use, or a human-readable reason), not the
	// dispatch payload object. The custom unmarshaler fills whichever shape
	// the frame has; it is not a field of its own on the wire.
	MessageText string `json:"-"`
	Attempt     int    `json:"attempt,omitempty"`
	Code        string `json:"code,omitempty"`
	Got         string `json:"got,omitempty"`
}

// UnmarshalJSON reads `message` as a dispatch payload only when it is an
// object. The router's `error` frame carries a human-readable string in the
// same field (protocol/schema/error.json), so a plain struct decode would fail
// and the daemon would drop the frame instead of logging it.
func (i *Inbound) UnmarshalJSON(raw []byte) error {
	var shadow struct {
		Type      string          `json:"type"`
		Protocol  int             `json:"protocol"`
		ExpiresAt string          `json:"expires_at"`
		Message   json.RawMessage `json:"message"`
		Attempt   int             `json:"attempt"`
		Code      string          `json:"code"`
		Got       string          `json:"got"`
	}
	if err := json.Unmarshal(raw, &shadow); err != nil {
		return err
	}
	*i = Inbound{
		Type:      shadow.Type,
		Protocol:  shadow.Protocol,
		ExpiresAt: shadow.ExpiresAt,
		Attempt:   shadow.Attempt,
		Code:      shadow.Code,
		Got:       shadow.Got,
	}
	if len(shadow.Message) > 0 {
		trimmed := strings.TrimSpace(string(shadow.Message))
		if strings.HasPrefix(trimmed, "{") {
			var msg Message
			if err := json.Unmarshal(shadow.Message, &msg); err != nil {
				return err
			}
			i.Message = &msg
		} else if trimmed != "null" {
			// The router error frame puts a string in `message`
			// (protocol/schema/error.json). Keep it: it is the id the
			// daemon has to resolve, or the reason to log.
			var text string
			if err := json.Unmarshal(shadow.Message, &text); err != nil {
				return err
			}
			i.MessageText = text
		}
	}
	return nil
}

// Ack confirms the daemon's progress on one message, in two stages:
//
//	{"type":"ack","stage":"daemon","message_id":"msg_…"}
//	{"type":"ack","stage":"orca","message_id":"msg_…","orca_message_id":"msg_…","request_id":"msg_…"}
//
// A daemon-stage ack must not carry orca_message_id: nothing has been sent yet.
// OrcaMessageID becomes the reply's requestId (design F4/F9); RequestID repeats
// it for the daemon's own readers and is optional in the schema.
type Ack struct {
	Type          string `json:"type"`
	Stage         string `json:"stage"`
	MessageID     string `json:"message_id"`
	OrcaMessageID string `json:"orca_message_id,omitempty"`
	RequestID     string `json:"request_id,omitempty"`
}

// NewDaemonAck builds the receipt ack: the daemon took the dispatch into its
// outbox, before the Orca CLI runs.
func NewDaemonAck(messageID string) Ack {
	return Ack{Type: TypeAck, Stage: StageDaemon, MessageID: messageID}
}

// NewAck builds the Orca-stage ack: the CLI accepted the send.
func NewAck(messageID, orcaMessageID string) Ack {
	return Ack{
		Type:          TypeAck,
		Stage:         StageOrca,
		MessageID:     messageID,
		OrcaMessageID: orcaMessageID,
		RequestID:     orcaMessageID,
	}
}

// Nack reports that this attempt did not deliver the message.
type Nack struct {
	Type      string `json:"type"`
	MessageID string `json:"message_id"`
	Reason    string `json:"reason"`
	Code      string `json:"code"`
}

// NewNack builds a nack frame.
func NewNack(messageID, reason, code string) Nack {
	return Nack{Type: TypeNack, MessageID: messageID, Reason: reason, Code: code}
}

// Reply kinds. One request may get several answers (an answer, progress, an
// error), and the router keeps each of them as its own message.
const (
	ReplyKindReply    = "reply"
	ReplyKindProgress = "progress"
	ReplyKindError    = "error"
)

// Reply carries a bot's answer back to the Worker. RequestID is the relay
// message id being answered, so several frames may carry the same value (one
// request : N answers); Kind labels which answer this is.
type Reply struct {
	Type          string `json:"type"`
	RequestID     string `json:"request_id"`
	OrcaMessageID string `json:"orca_message_id"`
	Kind          string `json:"kind,omitempty"`
	Body          string `json:"body"`
	FromHandle    string `json:"from_handle"`
}

// NewReply builds a reply frame. An empty kind means an answer, which is what
// a bot replying without a label intends (protocol/README, Local MCP `kind`).
func NewReply(requestID, orcaMessageID, kind, body, fromHandle string) Reply {
	if kind == "" {
		kind = ReplyKindReply
	}
	return Reply{Type: TypeReply, RequestID: requestID, OrcaMessageID: orcaMessageID, Kind: kind, Body: body, FromHandle: fromHandle}
}
