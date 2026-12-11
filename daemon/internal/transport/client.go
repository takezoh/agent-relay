// Package transport is the daemon's WebSocket client for the Worker.
//
// One connection at a time. It reconnects with exponential backoff and jitter,
// sends a hello frame on open, and keeps the link alive with protocol pings.
// Run only returns when its context is cancelled: a refused connection, a
// dropped socket, a rejected credential and a failing heartbeat are all reasons
// to wait and try again, because a daemon that exits is a device that silently
// disappears. The operator stops it with Ctrl-C / the service manager.
package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// Errors that stop the reconnect loop.
var (
	// ErrUnauthorized means the Worker rejected the Service Token (401/403 or
	// a policy-violation close). It is reported (ReasonCode) and retried: the
	// cause may be fixed on the Worker side while the daemon keeps running, and
	// exiting would take the device offline until someone notices.
	ErrUnauthorized = errors.New("worker rejected the device credential")
	// ErrNotConnected means Send was called while the socket is down.
	ErrNotConnected = errors.New("not connected to the worker")
)

// Conn is the socket surface the client needs; tests substitute a fake.
type Conn interface {
	Read(ctx context.Context) ([]byte, error)
	Write(ctx context.Context, data []byte) error
	Ping(ctx context.Context) error
	Close(code websocket.StatusCode, reason string) error
}

// Dialer opens one connection.
type Dialer func(ctx context.Context, url string, headers http.Header) (Conn, error)

// Options configures a Client.
type Options struct {
	URL     string
	Headers http.Header
	// Hello builds the frame sent immediately after each open.
	Hello func(ctx context.Context) (contract.Hello, error)
	// OnFrame handles one inbound frame and may return a frame to answer with.
	OnFrame func(ctx context.Context, frame contract.Inbound) (any, error)

	Heartbeat    time.Duration
	PingTimeout  time.Duration
	WriteTimeout time.Duration

	BaseDelay time.Duration
	MaxDelay  time.Duration
	// Jitter spreads retries; it receives the raw delay and returns the delay
	// to actually wait for. Nil uses +-20%.
	Jitter func(time.Duration) time.Duration

	// Dial is injectable. Nil uses the real WebSocket dialer.
	Dial Dialer
	// Log receives connection events. Nil discards them.
	Log func(format string, args ...any)
}

// Client owns the connection and the reconnect loop.
type Client struct {
	opts Options
	dial Dialer
	log  func(string, ...any)

	mu   sync.Mutex
	conn Conn
}

// New validates the options and returns a client.
func New(opts Options) (*Client, error) {
	if strings.TrimSpace(opts.URL) == "" {
		return nil, errors.New("worker URL is empty")
	}
	if opts.Hello == nil {
		return nil, errors.New("hello builder is required")
	}
	if opts.Heartbeat <= 0 {
		opts.Heartbeat = 30 * time.Second
	}
	if opts.PingTimeout <= 0 {
		opts.PingTimeout = 10 * time.Second
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = 15 * time.Second
	}
	if opts.BaseDelay <= 0 {
		opts.BaseDelay = time.Second
	}
	if opts.MaxDelay <= 0 {
		opts.MaxDelay = 60 * time.Second
	}
	if opts.Jitter == nil {
		opts.Jitter = defaultJitter
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	dial := opts.Dial
	if dial == nil {
		dial = DefaultDialer
	}
	if opts.Headers == nil {
		opts.Headers = http.Header{}
	}
	return &Client{opts: opts, dial: dial, log: logf}, nil
}

// Run connects and reconnects until ctx is cancelled. It never returns because
// a connection failed: only the caller can stop it. The returned error is
// ctx.Err().
func (c *Client) Run(ctx context.Context) error {
	attempt := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		started := time.Now()
		err := c.connectOnce(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) >= 30*time.Second {
			attempt = 0
		}
		attempt++
		reason := ReasonCode(err)
		if err != nil {
			// The code is for grouping; the detail is what the operator acts on:
			// the dial error, or the HTTP status, cf-ray and body snippet of a
			// refused upgrade. Describe drops every credential value.
			c.log("connection failed (reason=%s): %s; retrying", reason, Describe(err, c.opts.URL, c.opts.Headers))
		}
		delay := Backoff(attempt, c.opts.BaseDelay, c.opts.MaxDelay, c.opts.Jitter)
		c.log("reconnecting in %s (reason=%s)", delay.Round(time.Millisecond), reason)
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// stageError names the step that failed, so ReasonCode can report a fixed code
// instead of repeating the error text (which may hold a URL).
type stageError struct {
	stage string
	err   error
}

func (e *stageError) Error() string { return e.stage + ": " + e.err.Error() }
func (e *stageError) Unwrap() error { return e.err }

// ReasonCode classifies a connection failure into a short, credential-free code
// for grouping in logs: `credential_rejected_403`, `handshake_http_404`, `dial_failed`,
// `hello_failed`, `read_failed`, `heartbeat_failed`, `timeout`, `none`.
func ReasonCode(err error) string {
	if err == nil {
		return "none"
	}
	var stage *stageError
	var status *StatusError
	switch {
	case errors.Is(err, ErrUnauthorized):
		if errors.As(err, &status) {
			return fmt.Sprintf("credential_rejected_%d", status.Code)
		}
		return "credential_rejected"
	case errors.As(err, &status):
		return fmt.Sprintf("handshake_http_%d", status.Code)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case errors.As(err, &stage):
		return stage.stage + "_failed"
	default:
		return "connection_lost"
	}
}

// Backoff computes the wait before attempt number `attempt` (1-based).
func Backoff(attempt int, base, max time.Duration, jitter func(time.Duration) time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if attempt > 16 {
		attempt = 16
	}
	delay := base
	for i := 1; i < attempt; i++ {
		delay *= 2
		if delay >= max {
			delay = max
			break
		}
	}
	if delay > max {
		delay = max
	}
	if jitter != nil {
		delay = jitter(delay)
	}
	if delay < 0 {
		return 0
	}
	if delay > max {
		return max
	}
	return delay
}

func defaultJitter(d time.Duration) time.Duration {
	spread := int64(d) / 5 // +-20%
	if spread <= 0 {
		return d
	}
	offset := rand.Int64N(2*spread+1) - spread
	return d + time.Duration(offset)
}

// Send writes one frame on the current connection. Safe to call from other
// goroutines (the reply poller uses it).
func (c *Client) Send(frame any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("encode frame: %w", err)
	}
	c.mu.Lock()
	conn := c.conn
	c.mu.Unlock()
	if conn == nil {
		return ErrNotConnected
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.opts.WriteTimeout)
	defer cancel()
	if err := conn.Write(ctx, raw); err != nil {
		return fmt.Errorf("write frame: %w", err)
	}
	return nil
}

// Connected reports whether a socket is currently open.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn != nil
}

func (c *Client) connectOnce(ctx context.Context) error {
	conn, err := c.dial(ctx, c.opts.URL, c.opts.Headers)
	if err != nil {
		if isUnauthorized(err) {
			return fmt.Errorf("%w: %w", ErrUnauthorized, err)
		}
		return &stageError{stage: "dial", err: err}
	}
	c.setConn(conn)
	defer func() {
		c.setConn(nil)
		_ = conn.Close(websocket.StatusNormalClosure, "daemon reconnecting")
	}()

	c.log("connected to %s", redactedURL(c.opts.URL))

	hello, err := c.opts.Hello(ctx)
	if err != nil {
		return &stageError{stage: "hello", err: err}
	}
	if err := c.writeJSON(ctx, conn, hello); err != nil {
		return &stageError{stage: "hello", err: err}
	}

	hbCtx, stopHeartbeat := context.WithCancel(ctx)
	defer stopHeartbeat()
	heartbeatErr := make(chan error, 1)
	go c.heartbeat(hbCtx, conn, heartbeatErr)

	readErr := make(chan error, 1)
	go func() { readErr <- c.readLoop(ctx, conn) }()

	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-heartbeatErr:
		return err
	case err := <-readErr:
		return err
	}
}

func (c *Client) heartbeat(ctx context.Context, conn Conn, out chan<- error) {
	ticker := time.NewTicker(c.opts.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			pingCtx, cancel := context.WithTimeout(ctx, c.opts.PingTimeout)
			err := conn.Ping(pingCtx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				_ = conn.Close(websocket.StatusPolicyViolation, "heartbeat failed")
				out <- &stageError{stage: "heartbeat", err: err}
				return
			}
		}
	}
}

func (c *Client) readLoop(ctx context.Context, conn Conn) error {
	for {
		raw, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if isUnauthorized(err) {
				return fmt.Errorf("%w: %v", ErrUnauthorized, err)
			}
			return &stageError{stage: "read", err: err}
		}
		var frame contract.Inbound
		if err := json.Unmarshal(raw, &frame); err != nil {
			c.log("ignoring frame that is not JSON: %v", err)
			continue
		}
		if c.opts.OnFrame == nil {
			continue
		}
		reply, err := c.opts.OnFrame(ctx, frame)
		if err != nil {
			c.log("frame %q failed: %v", frame.Type, err)
			continue
		}
		if reply == nil {
			continue
		}
		if err := c.writeJSON(ctx, conn, reply); err != nil {
			return &stageError{stage: "write", err: err}
		}
	}
}

func (c *Client) writeJSON(ctx context.Context, conn Conn, frame any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return fmt.Errorf("encode: %w", err)
	}
	writeCtx, cancel := context.WithTimeout(ctx, c.opts.WriteTimeout)
	defer cancel()
	return conn.Write(writeCtx, raw)
}

func (c *Client) setConn(conn Conn) {
	c.mu.Lock()
	c.conn = conn
	c.mu.Unlock()
}

func isUnauthorized(err error) bool {
	var status *StatusError
	if errors.As(err, &status) {
		return status.Code == http.StatusUnauthorized || status.Code == http.StatusForbidden
	}
	if code := websocket.CloseStatus(err); code == websocket.StatusPolicyViolation {
		return true
	}
	return false
}

// DefaultDialer dials with the Access Service Token headers.
func DefaultDialer(ctx context.Context, url string, headers http.Header) (Conn, error) {
	conn, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		// Any HTTP answer is a StatusError, not only 401/403: a 404 from a
		// moved route or a 5xx from the edge must read as what it is, with its
		// cf-ray and body, rather than as a bare dial failure.
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, statusErrorFrom(resp)
		}
		return nil, err
	}
	conn.SetReadLimit(8 << 20)
	return &wsConn{conn: conn}, nil
}

// wsConn adapts coder/websocket to Conn.
type wsConn struct {
	conn *websocket.Conn
}

func (w *wsConn) Read(ctx context.Context) ([]byte, error) {
	typ, data, err := w.conn.Read(ctx)
	if err != nil {
		return nil, err
	}
	if typ != websocket.MessageText {
		return nil, fmt.Errorf("unexpected websocket message type %d", typ)
	}
	return data, nil
}

func (w *wsConn) Write(ctx context.Context, data []byte) error {
	return w.conn.Write(ctx, websocket.MessageText, data)
}

func (w *wsConn) Ping(ctx context.Context) error { return w.conn.Ping(ctx) }

func (w *wsConn) Close(code websocket.StatusCode, reason string) error {
	return w.conn.Close(code, reason)
}
