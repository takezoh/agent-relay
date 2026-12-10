package mcpbridge

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// fakeConn is one side of the relay: Read returns what the test queues, Write
// records what the relay sends, and writeErr makes every Write fail.
type fakeConn struct {
	in       chan jsonrpc.Message
	writeErr error

	mu      sync.Mutex
	written []jsonrpc.Message
	closed  chan struct{}
	once    sync.Once
}

func newFakeConn() *fakeConn {
	return &fakeConn{in: make(chan jsonrpc.Message, 8), closed: make(chan struct{})}
}

func (c *fakeConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	select {
	case msg, ok := <-c.in:
		if !ok {
			return nil, io.EOF
		}
		return msg, nil
	case <-c.closed:
		return nil, errors.New("closed")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *fakeConn) Write(_ context.Context, msg jsonrpc.Message) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writeErr != nil {
		return c.writeErr
	}
	c.written = append(c.written, msg)
	return nil
}

func (c *fakeConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *fakeConn) messages() []jsonrpc.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]jsonrpc.Message(nil), c.written...)
}

func call(t *testing.T, id string, method string) *jsonrpc.Request {
	t.Helper()
	rid, err := jsonrpc.MakeID(id)
	if err != nil {
		t.Fatal(err)
	}
	return &jsonrpc.Request{ID: rid, Method: method, Params: json.RawMessage(`{}`)}
}

func relayAsync(client, server Conn, redact func(string) string) <-chan error {
	done := make(chan error, 1)
	go func() { done <- Relay(context.Background(), client, server, redact) }()
	return done
}

func wait(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("relay did not end")
		return nil
	}
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRelayCopiesBothWaysUnchangedAndEndsCleanlyAtEOF(t *testing.T) {
	client, server := newFakeConn(), newFakeConn()
	done := relayAsync(client, server, nil)

	request := call(t, "1", "tools/list")
	notification := &jsonrpc.Request{Method: "notifications/initialized"}
	client.in <- request
	client.in <- notification
	eventually(t, func() bool { return len(server.messages()) == 2 })
	if server.messages()[0] != request || server.messages()[1] != notification {
		t.Fatalf("server got %v, want the client's messages as they were", server.messages())
	}

	response := &jsonrpc.Response{ID: request.ID, Result: json.RawMessage(`{"tools":[]}`)}
	server.in <- response
	eventually(t, func() bool { return len(client.messages()) == 1 })
	if client.messages()[0] != response {
		t.Fatalf("client got %v, want the server's response as it was", client.messages())
	}

	close(client.in) // the bot closed stdin
	if err := wait(t, done); err != nil {
		t.Fatalf("Relay at EOF = %v, want nil", err)
	}
}

// A bot that sends its last call and closes stdin still gets the answer.
func TestRelayDeliversPendingAnswersAfterTheClientCloses(t *testing.T) {
	client, server := newFakeConn(), newFakeConn()
	done := relayAsync(client, server, nil)

	request := call(t, "3", "tools/call")
	client.in <- request
	close(client.in)
	eventually(t, func() bool { return len(server.messages()) == 1 })
	select {
	case <-done:
		t.Fatal("the relay ended before the pending answer arrived")
	case <-time.After(50 * time.Millisecond):
	}
	response := &jsonrpc.Response{ID: request.ID, Result: json.RawMessage(`{}`)}
	server.in <- response
	if err := wait(t, done); err != nil {
		t.Fatalf("Relay = %v, want nil", err)
	}
	if got := client.messages(); len(got) != 1 || got[0] != response {
		t.Fatalf("client got %v, want the pending answer", got)
	}
}

func TestRelayStopsWaitingForAnswersAfterTheDrainTimeout(t *testing.T) {
	saved := DrainTimeout
	DrainTimeout = 20 * time.Millisecond
	t.Cleanup(func() { DrainTimeout = saved })
	client, server := newFakeConn(), newFakeConn()
	done := relayAsync(client, server, nil)
	client.in <- call(t, "4", "tools/call")
	close(client.in)
	if err := wait(t, done); err != nil {
		t.Fatalf("Relay = %v, want nil", err)
	}
}

func TestRelayAnswersARequestTheServerCannotTakeAndEnds(t *testing.T) {
	client, server := newFakeConn(), newFakeConn()
	server.writeErr = errors.New(`Post "http://h:8765/t/secret-token/mcp": connection refused`)
	done := relayAsync(client, server, Redactor("secret-token"))

	client.in <- call(t, "7", "tools/call")
	err := wait(t, done)
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("Relay = %v, want the server's write error", err)
	}
	msgs := client.messages()
	if len(msgs) != 1 {
		t.Fatalf("client got %d messages, want one error reply", len(msgs))
	}
	reply, ok := msgs[0].(*jsonrpc.Response)
	if !ok || reply.Error == nil {
		t.Fatalf("client got %#v, want an error response", msgs[0])
	}
	if reply.ID.Raw() != "7" {
		t.Fatalf("reply id = %v, want 7", reply.ID.Raw())
	}
	text := reply.Error.Error()
	if strings.Contains(text, "secret-token") || !strings.Contains(text, "/t/<token>/mcp") {
		t.Fatalf("reply must name the endpoint without its token: %q", text)
	}
}

func TestRelayEndsWhenTheServerSideEnds(t *testing.T) {
	client, server := newFakeConn(), newFakeConn()
	done := relayAsync(client, server, nil)
	close(server.in)
	if err := wait(t, done); err != nil {
		t.Fatalf("Relay = %v, want nil", err)
	}
	select {
	case <-client.closed:
	default:
		t.Fatal("the client side must be closed when the server side ends")
	}
}

func TestFailedReplyOnlyForCalls(t *testing.T) {
	if FailedReply(&jsonrpc.Request{Method: "notifications/initialized"}, "x") != nil {
		t.Fatal("a notification expects no answer")
	}
	if FailedReply(&jsonrpc.Response{}, "x") != nil {
		t.Fatal("a response expects no answer")
	}
	if FailedReply(call(t, "1", "ping"), "x") == nil {
		t.Fatal("a call must get an error reply")
	}
}

func TestTokenPath(t *testing.T) {
	for raw, want := range map[string]string{
		"http://host.docker.internal:8765/t/abc/mcp": "abc",
		"https://127.0.0.1:8765/t/abc/mcp":           "abc",
		"http://127.0.0.1:8765/mcp":                  "",
		"http://127.0.0.1:8765/t/abc/sse":            "",
		"http://127.0.0.1:8765/t//mcp":               "",
		"ftp://127.0.0.1/t/abc/mcp":                  "",
		"/t/abc/mcp":                                 "",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := TokenPath(u)
		if got != want || ok != (want != "") {
			t.Errorf("TokenPath(%q) = %q, %v; want %q", raw, got, ok, want)
		}
	}
}
