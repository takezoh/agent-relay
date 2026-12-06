// Package relay is the daemon's resident loop.
//
// Every side effect the loop performs is a port declared in ports.go: sending a
// message (DeliveryPort), receiving answers (ReplyPort), the Worker connection
// (TransportPort), the outbox (StatePort) and the clock. The pure parts — the
// dispatch state machine (internal/dispatch), bot snapshot freshness
// (internal/device) — take their inputs as arguments or as functions and are
// tested on their own.
//
// The design (docs/design/design-20261206-relay-redesign.md, 2.x) puts the
// Orca CLI on the far side of these ports: nothing above this file knows about
// `--from`, `--on`, the agent-session environment or the CLI's refusal codes.
// adapters/orca (OrcaCliAdapter) absorbs all of it.
//
// Because of that split, `internal/relay/fake` can drive the whole
// delivery → reply cycle (hello, dispatch, daemon ack, orca ack, reply, inbox)
// inside `go test`, with no network, no Orca process and no Cloudflare.
package relay

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wss"
)

// Delivery is one outbound message as the relay knows it: the Worker's ids and
// the text. It carries nothing Orca-specific — no sender handle, no server
// host, no argv, and no Orca message id (that comes back in the Receipt). The
// adapter decides how to turn this into one CLI invocation.
type Delivery struct {
	// MessageID is the relay message id (for logs and the reply hint only).
	MessageID string
	// BotID is the recipient as the protocol carries it (message.bot_id).
	BotID string
	// BotName is the display name, for logs.
	BotName string
	Subject string
	Body    string
}

// Receipt is what a DeliveryPort returns once the message left. Ref is the
// sending side's own id for it (Orca's messageId); the relay treats it as
// opaque correlation data and echoes it back on the reply.
type Receipt struct {
	Ref string
}

// DeliveryPort sends one message to one bot. The implementation owns every
// rule of the transport (sanitising, sender handle, host resolution, refusal
// classification); a failure may or may not mean "not delivered", and only the
// implementation knows which.
type DeliveryPort interface {
	Deliver(ctx context.Context, d Delivery) (Receipt, error)
}

// Via names the path an answer came in on, as stored on the outbox record.
type Via string

const (
	// ViaMCPTool is the Local MCP `send_message` tool (the durable path).
	ViaMCPTool Via = "mcp_tool"
	// ViaMailbox is the Orca mailbox (`orchestration check`, opt-in fallback).
	ViaMailbox Via = "mailbox"
)

// Reply is one bot answer a ReplyPort found, already expressed in relay terms.
type Reply struct {
	// ReplyTo is the token the answer carries: a relay message id, or an id the
	// outbox can resolve (Orca's message id, the idempotency key).
	ReplyTo string
	Body    string
	// Kind is the wire kind ("reply", "progress", "error"); empty means reply.
	Kind string
	// Ref is the source's own id for this answer (the mailbox mail id), used to
	// recognise the same answer on a later poll. Empty when the source has none.
	Ref string
	// FromHandle is what the source says answered, for diagnostics only.
	FromHandle string
	Via        Via
}

// ReplyPort pulls the answers one source holds. It is the opt-in, pull-based
// form (the Orca mailbox); the Local MCP tool answers push through the loop's
// OnClient sink instead, because a tool call must be answered synchronously.
type ReplyPort interface {
	Poll(ctx context.Context) ([]Reply, error)
}

// ErrNoMailbox is a MailboxReplies port with no terminal handle. The mailbox is
// opt-in, so this is a configuration error, not something to retry.
var ErrNoMailbox = errors.New("reply port: no Orca terminal handle configured for the mailbox")

// OrcaPort is the Orca CLI: the only part of the daemon that starts a process.
type OrcaPort interface {
	// BotList is `orca bot list --json`.
	BotList(ctx context.Context) ([]orca.Bot, error)
	// SendDetailed is `orca orchestration send` plus the outcome classification.
	SendDetailed(ctx context.Context, req orca.SendRequest) (orca.SendResult, error)
	// Check is `orca orchestration check --peek --json` (reply polling).
	Check(ctx context.Context, terminal string) ([]orca.Mail, error)
}

// TransportPort opens one connection to the Worker. `Connect` covers the whole
// network surface: a fake returns an in-memory pipe instead of a socket.
type TransportPort interface {
	Connect(ctx context.Context, url string, headers http.Header) (wss.Conn, error)
}

// Conn is one Worker socket (Read/Write/Ping/Close). It is wss.Conn so the
// real client and the fakes speak the same interface.
type Conn = wss.Conn

// StatePort is the outbox the dispatch state machine reads and writes.
type StatePort = dispatch.Store

// Clock is the only source of "now" in the loop; tests hand in a fixed one.
type Clock interface {
	Now() time.Time
}

// DialTransport adapts a wss dialer (the real WebSocket dialer) to TransportPort.
type DialTransport struct {
	Dial wss.Dialer
}

// Connect implements TransportPort.
func (t DialTransport) Connect(ctx context.Context, url string, headers http.Header) (wss.Conn, error) {
	return t.Dial(ctx, url, headers)
}

// CloseCode is the websocket status the loop uses when it closes a connection.
const CloseCode = websocket.StatusNormalClosure
