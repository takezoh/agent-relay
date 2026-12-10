// Package mcpbridge relays MCP JSON-RPC messages between two connections, such
// as a bot's stdio and the Local MCP server's Streamable HTTP endpoint.
//
// It exists because Orca (1.4.286) refuses to register an MCP server whose URL
// is plain http on a host other than localhost: a bot inside a sandbox VM cannot
// be given http://host.docker.internal:<port>/t/<token>/mcp. Orca runs no such
// check on a command, so the VM's bots are given `relayd mcp-stdio --url <that
// URL>`, which speaks stdio to the bot and HTTP to the Local MCP server.
//
// The relay does not read or change the messages. Relay is the whole logic and
// takes the two sides as Conn, so tests drive it with in-memory connections.
package mcpbridge

import (
	"context"
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// Conn is one side of the relay. mcp.Connection satisfies it.
type Conn interface {
	Read(context.Context) (jsonrpc.Message, error)
	Write(context.Context, jsonrpc.Message) error
	Close() error
}

// DrainTimeout bounds how long Relay waits, after the client closed its input,
// for the answers to the requests it had already sent.
var DrainTimeout = 2 * time.Minute

// Relay copies every message the client sends to the server and every message
// the server sends to the client, until either side ends. It then closes both
// and returns the first error that is not the end of input.
//
// When the client ends its input (a bot that closes stdin), the answers to the
// requests it already sent still reach it: Relay waits for them, up to
// DrainTimeout, before it closes.
//
// When the server cannot take a request (the Local MCP server is down, or it
// refused the token), the client gets a JSON-RPC error for that request before
// the relay ends, so the bot sees why instead of waiting for an answer.
// redact cleans the error text before it reaches the client; nil keeps it.
func Relay(ctx context.Context, client, server Conn, redact func(string) string) error {
	if redact == nil {
		redact = func(s string) string { return s }
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		once  sync.Once
		first error
		wg    sync.WaitGroup
	)
	finish := func(err error) {
		once.Do(func() {
			first = err
			cancel()
			_ = client.Close()
			_ = server.Close()
		})
	}
	open := newPending()

	wg.Add(2)
	go func() {
		defer wg.Done()
		// A request is counted before it is written, so an answer that comes
		// back at once always finds it.
		err := pump(ctx, client, server, open.sent, nil, func(msg jsonrpc.Message, err error) {
			if reply := FailedReply(msg, redact(err.Error())); reply != nil {
				_ = client.Write(ctx, reply)
			}
		})
		if errors.Is(err, io.EOF) {
			// The client is done sending; let the answers it waits for arrive.
			select {
			case <-open.drained():
			case <-ctx.Done():
			case <-time.After(DrainTimeout):
			}
		}
		finish(err)
	}()
	go func() {
		defer wg.Done()
		// An answer is counted once it is written, so the relay never closes the
		// client before the last answer reached it.
		finish(pump(ctx, server, client, nil, open.answered, nil))
	}()
	wg.Wait()

	if first == nil || errors.Is(first, io.EOF) || errors.Is(first, context.Canceled) {
		return nil
	}
	return first
}

// pump copies messages from src to dst until a read or a write fails. before
// and after (if set) observe each message around its write; a failed write is
// reported to onWriteError (if set) before pump returns.
func pump(ctx context.Context, src, dst Conn, before, after func(jsonrpc.Message), onWriteError func(jsonrpc.Message, error)) error {
	for {
		msg, err := src.Read(ctx)
		if err != nil {
			return err
		}
		if before != nil {
			before(msg)
		}
		if err := dst.Write(ctx, msg); err != nil {
			if onWriteError != nil {
				onWriteError(msg, err)
			}
			return err
		}
		if after != nil {
			after(msg)
		}
	}
}

// pending counts the client's requests that have no answer yet.
type pending struct {
	mu    sync.Mutex
	ids   map[any]bool
	empty chan struct{} // closed while ids is empty
}

func newPending() *pending {
	p := &pending{ids: map[any]bool{}, empty: make(chan struct{})}
	close(p.empty)
	return p
}

// sent records a request the client sent to the server.
func (p *pending) sent(msg jsonrpc.Message) {
	req, ok := msg.(*jsonrpc.Request)
	if !ok || !req.ID.IsValid() {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ids) == 0 {
		p.empty = make(chan struct{})
	}
	p.ids[req.ID.Raw()] = true
}

// answered records a response the server sent to the client.
func (p *pending) answered(msg jsonrpc.Message) {
	resp, ok := msg.(*jsonrpc.Response)
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.ids[resp.ID.Raw()] {
		return
	}
	delete(p.ids, resp.ID.Raw())
	if len(p.ids) == 0 {
		close(p.empty)
	}
}

// drained is closed once no request waits for its answer.
func (p *pending) drained() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.empty
}

// FailedReply is the JSON-RPC error a client gets for a request that could not
// be delivered, or nil for a message that expects no answer (a notification or
// a response).
func FailedReply(msg jsonrpc.Message, reason string) jsonrpc.Message {
	req, ok := msg.(*jsonrpc.Request)
	if !ok || !req.ID.IsValid() {
		return nil
	}
	return &jsonrpc.Response{
		ID: req.ID,
		Error: &jsonrpc.Error{
			Code:    jsonrpc.CodeInternalError,
			Message: "agent_relay: the relay daemon's Local MCP server did not take the request: " + reason,
		},
	}
}

// TokenPath reports whether u is a Local MCP endpoint, http(s)://host/t/<token>/mcp,
// and returns its token. It is how the daemon registers a bot's tool.
func TokenPath(u *url.URL) (token string, ok bool) {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	token, tail, found := strings.Cut(strings.TrimPrefix(u.Path, "/t/"), "/")
	if !strings.HasPrefix(u.Path, "/t/") || !found || tail != "mcp" || token == "" {
		return "", false
	}
	return token, true
}

// Redactor replaces every occurrence of the token with "<token>", so the URL can
// appear in logs and errors the way the daemon logs its own endpoint.
func Redactor(token string) func(string) string {
	if token == "" {
		return func(s string) string { return s }
	}
	return func(s string) string { return strings.ReplaceAll(s, token, "<token>") }
}
