// Package host is the daemon's resident loop: one WebSocket to the router, on
// which the daemon is a device and its Orca bots are its Agents.
//
// Every side effect is a port declared here: handing a message to a bot
// (DeliveryPort), the Orca CLI (OrcaPort), the router connection
// (TransportPort) and the clock. The pure rules (the order of a hand-over pass,
// notify coalescing, the mail text) live in devices/orca/handoff and are tested on
// their own; internal/relay/fake drives the whole loop inside `go test`.
package host

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// Delivery is one message for one bot, as the relay knows it. It carries
// nothing Orca-specific: the adapter decides how to turn it into a CLI call.
type Delivery struct {
	// IdempotencyKey identifies this hand-over (handoff.IdempotencyKey); the
	// adapter keys the Orca send by it, so a repeat delivers nothing new.
	IdempotencyKey string
	BotID          string
	Subject        string
	Body           string
	// Chat is the bot chat to deliver into: threadchat.NewChat starts one, a
	// chat id continues it, and empty leaves it to the sending side.
	Chat string
}

// Receipt is the sending side's id for a delivered message (Orca's messageId)
// and the chat it landed in, when the sending side said so.
type Receipt struct {
	Ref    string
	ChatID string
}

// DeliveryPort sends one message to one bot.
type DeliveryPort interface {
	Deliver(ctx context.Context, d Delivery) (Receipt, error)
}

// OrcaPort is the Orca CLI: the only part of the daemon that starts a process.
type OrcaPort interface {
	// BotList is `orca bot list --json`.
	BotList(ctx context.Context) ([]orca.Bot, error)
	// SendDetailed is `orca orchestration send` plus the outcome classification.
	SendDetailed(ctx context.Context, req orca.SendRequest) (orca.SendResult, error)
}

// TransportPort opens one connection to the router. A fake returns an
// in-memory pipe instead of a socket.
type TransportPort interface {
	Connect(ctx context.Context, url string, headers http.Header) (transport.Conn, error)
}

// Conn is one router socket (Read/Write/Ping/Close).
type Conn = transport.Conn

// Clock is the only source of "now" in the loop; tests hand in a fixed one.
type Clock interface {
	Now() time.Time
}

// DialTransport adapts a wss dialer (the real WebSocket dialer) to TransportPort.
type DialTransport struct {
	Dial transport.Dialer
}

// Connect implements TransportPort.
func (t DialTransport) Connect(ctx context.Context, url string, headers http.Header) (transport.Conn, error) {
	return t.Dial(ctx, url, headers)
}

// CloseCode is the websocket status the loop uses when it closes a connection.
const CloseCode = websocket.StatusNormalClosure
