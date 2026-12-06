// Package relay is the daemon's resident loop.
//
// Every side effect the loop performs is a port declared in ports.go: the Orca
// CLI (process spawn), the Worker connection (network), the outbox (disk) and
// the clock. The pure parts — the dispatch state machine (internal/dispatch),
// bot snapshot freshness (internal/device) and the `--on` host resolution
// (adapters/orca) — take their inputs as arguments or as functions and are
// tested on their own.
//
// Because of that split, `internal/relay/fake` can drive the whole
// delivery → reply cycle (hello, dispatch, daemon ack, orca ack, reply, inbox)
// inside `go test`, with no network, no Orca process and no Cloudflare.
package relay

import (
	"context"
	"net/http"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/wss"
)

// OrcaPort is the Orca CLI: the only part of the daemon that starts a process.
type OrcaPort interface {
	// ListBots is `orca bot list --json`.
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
