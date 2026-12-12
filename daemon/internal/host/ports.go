package host

import (
	"context"
	"net/http"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// TransportPort opens one connection to the router. A fake returns an
// in-memory pipe instead of a socket.
type TransportPort interface {
	Connect(ctx context.Context, url string, headers http.Header) (transport.Conn, error)
}

// Conn is one router socket (Read/Write/Ping/Close).
type Conn = transport.Conn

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
