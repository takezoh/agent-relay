// Package protocol holds the frames exchanged with the Worker's Durable
// Object. The shapes mirror server/src/durable-object.ts; the Worker is the
// authority for message state, so this package only encodes and decodes.
package protocol

const (
	// Version is the protocol revision advertised in `hello`.
	Version = 1

	TypeHello    = "hello"
	TypeDispatch = "dispatch"
	TypeAck      = "ack"
	TypeNack     = "nack"
	TypeReply    = "reply"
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
type Hello struct {
	Type     string `json:"type"`
	Protocol int    `json:"protocol"`
	Device   Device `json:"device"`
	Bots     []Bot  `json:"bots"`
}

// NewHello builds a hello frame with the current protocol version.
func NewHello(device Device, bots []Bot) Hello {
	if bots == nil {
		bots = []Bot{}
	}
	return Hello{Type: TypeHello, Protocol: Version, Device: device, Bots: bots}
}

// Message is the dispatch payload.
type Message struct {
	MessageID string `json:"message_id"`
	BotID     string `json:"bot_id,omitempty"`
	BotName   string `json:"bot_name,omitempty"`
	Subject   string `json:"subject,omitempty"`
	Body      string `json:"body"`
	ReplyTo   string `json:"reply_to,omitempty"`
	// IdempotencyKey is optional on the wire; the Worker's key is preferred
	// when present, otherwise the message id stands in for it.
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// Inbound is the union of frames the Worker can send. Unknown types keep an
// empty payload; the caller decides whether that is an error.
type Inbound struct {
	Type    string   `json:"type"`
	Message *Message `json:"message,omitempty"`
	Attempt int      `json:"attempt,omitempty"`
	Code    string   `json:"code,omitempty"`
	Got     string   `json:"got,omitempty"`
}

// Ack confirms that Orca accepted the message. OrcaMessageID becomes the
// reply's requestId (design F4/F9).
type Ack struct {
	Type          string `json:"type"`
	MessageID     string `json:"message_id"`
	OrcaMessageID string `json:"orca_message_id"`
	RequestID     string `json:"request_id"`
}

// NewAck builds an ack frame.
func NewAck(messageID, orcaMessageID string) Ack {
	return Ack{Type: TypeAck, MessageID: messageID, OrcaMessageID: orcaMessageID, RequestID: orcaMessageID}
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

// Reply carries a bot's answer back to the Worker.
type Reply struct {
	Type          string `json:"type"`
	RequestID     string `json:"request_id"`
	OrcaMessageID string `json:"orca_message_id"`
	Body          string `json:"body"`
	FromHandle    string `json:"from_handle"`
}

// NewReply builds a reply frame.
func NewReply(requestID, orcaMessageID, body, fromHandle string) Reply {
	return Reply{Type: TypeReply, RequestID: requestID, OrcaMessageID: orcaMessageID, Body: body, FromHandle: fromHandle}
}
