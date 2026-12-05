package localmcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// headerClient adds the loopback token header to every request.
type headerClient struct {
	token string
}

func (h headerClient) RoundTrip(req *http.Request) (*http.Response, error) {
	clone := req.Clone(req.Context())
	if h.token != "" {
		clone.Header.Set("Authorization", "Bearer "+h.token)
	}
	return http.DefaultTransport.RoundTrip(clone)
}

func newTestServer(t *testing.T, accept func(ctx context.Context, replyTo, content, kind string) (Accepted, error)) (*Server, *httptest.Server) {
	t.Helper()
	server, err := New(Options{
		Addr:   "127.0.0.1:0",
		Token:  "test-token-0123456789",
		Accept: accept,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	return server, ts
}

func connect(t *testing.T, endpoint string, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Transport: headerClient{token: token}, Timeout: 10 * time.Second},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func TestToolsListExposesSendMessage(t *testing.T) {
	_, ts := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		return Accepted{}, nil
	})
	session := connect(t, ts.URL+"/mcp", "test-token-0123456789")
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "send_message" {
		t.Fatalf("tools = %+v", tools.Tools)
	}
	schema, _ := json.Marshal(tools.Tools[0].InputSchema)
	for _, field := range []string{"reply_to", "content", "kind"} {
		if !strings.Contains(string(schema), `"`+field+`"`) {
			t.Fatalf("input schema is missing %q: %s", field, schema)
		}
	}
}

func TestSendMessageAcceptsKnownReplyTo(t *testing.T) {
	var got struct{ replyTo, content, kind string }
	_, ts := newTestServer(t, func(_ context.Context, replyTo, content, kind string) (Accepted, error) {
		got.replyTo, got.content, got.kind = replyTo, content, kind
		return Accepted{MessageID: "msg_1", RequestID: "msg_orca_1", State: "reply_received"}, nil
	})
	session := connect(t, ts.URL+"/mcp", "test-token-0123456789")
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "send_message",
		Arguments: map[string]any{
			"reply_to": "msg_1",
			"content":  "here is the answer",
			"kind":     "answer",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.IsError {
		t.Fatalf("unexpected tool error: %+v", result.Content)
	}
	// `answer` is the pre-Step-8 spelling and means `reply` (protocol/README).
	if got.replyTo != "msg_1" || got.content != "here is the answer" || got.kind != ReplyKindReply {
		t.Fatalf("handler args = %+v", got)
	}
	structured, _ := json.Marshal(result.StructuredContent)
	if !strings.Contains(string(structured), `"accepted":true`) {
		t.Fatalf("structured content = %s", structured)
	}
}

func TestSendMessageKindValuesAndDefault(t *testing.T) {
	cases := []struct {
		name string
		send map[string]any
		want string
	}{
		{"omitted is reply", map[string]any{"reply_to": "msg_1", "content": "x"}, ReplyKindReply},
		{"reply", map[string]any{"reply_to": "msg_1", "content": "x", "kind": "reply"}, ReplyKindReply},
		{"progress", map[string]any{"reply_to": "msg_1", "content": "x", "kind": "progress"}, ReplyKindProgress},
		{"error", map[string]any{"reply_to": "msg_1", "content": "x", "kind": "error"}, ReplyKindError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got string
			_, ts := newTestServer(t, func(_ context.Context, _, _, kind string) (Accepted, error) {
				got = kind
				return Accepted{MessageID: "msg_1", State: "reply_received"}, nil
			})
			session := connect(t, ts.URL+"/mcp", "test-token-0123456789")
			result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
				Name:      "send_message",
				Arguments: tc.send,
			})
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if result.IsError {
				t.Fatalf("unexpected tool error: %+v", result.Content)
			}
			if got != tc.want {
				t.Fatalf("kind = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSendMessageRefusesAnUnknownKind(t *testing.T) {
	accepted := false
	_, ts := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		accepted = true
		return Accepted{MessageID: "msg_1", State: "reply_received"}, nil
	})
	session := connect(t, ts.URL+"/mcp", "test-token-0123456789")
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"reply_to": "msg_1", "content": "x", "kind": "urgent"},
	})
	if err != nil {
		t.Fatalf("protocol error (the tool should report isError): %v", err)
	}
	if !result.IsError {
		t.Fatal("an unknown kind must be an error result")
	}
	if accepted {
		t.Fatal("an unknown kind must not reach the dispatcher")
	}
}

func TestSendMessageRefusesUnknownReplyTo(t *testing.T) {
	_, ts := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		return Accepted{}, errors.New("reply_to does not match any dispatched message")
	})
	session := connect(t, ts.URL+"/mcp", "test-token-0123456789")
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"reply_to": "msg_forged", "content": "hi"},
	})
	if err != nil {
		t.Fatalf("protocol error (the tool should report isError): %v", err)
	}
	if !result.IsError {
		t.Fatal("an unknown reply_to must be an error result")
	}
	text, _ := json.Marshal(result.Content)
	if !strings.Contains(string(text), "reply refused") {
		t.Fatalf("error text = %s", text)
	}
}

func TestSendMessageValidatesInput(t *testing.T) {
	called := false
	_, ts := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		called = true
		return Accepted{}, nil
	})
	session := connect(t, ts.URL+"/mcp", "test-token-0123456789")
	for _, args := range []map[string]any{
		{"content": "no reply_to"},
		{"reply_to": "msg_1"},
	} {
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "send_message", Arguments: args})
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if !result.IsError {
			t.Fatalf("arguments %v should be rejected", args)
		}
	}
	if called {
		t.Fatal("the handler must not run for invalid input")
	}
}

func TestTokenIsRequired(t *testing.T) {
	_, ts := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		return Accepted{}, nil
	})
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`
	for _, tc := range []struct {
		name   string
		token  string
		status int
	}{
		{"no token", "", http.StatusUnauthorized},
		{"wrong token", "not-the-token", http.StatusUnauthorized},
		{"right token", "test-token-0123456789", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("content-type", "application/json")
			req.Header.Set("accept", "application/json, text/event-stream")
			if tc.token != "" {
				req.Header.Set("Authorization", "Bearer "+tc.token)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.status)
			}
		})
	}
}

func TestTokenInPathIsAccepted(t *testing.T) {
	_, ts := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		return Accepted{}, nil
	})
	session := connect(t, ts.URL+"/t/test-token-0123456789/mcp", "")
	tools, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools through the token path: %v", err)
	}
	if len(tools.Tools) != 1 {
		t.Fatalf("tools = %+v", tools.Tools)
	}

	resp, err := http.Get(ts.URL + "/t/wrong-token/mcp")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong path token status = %d", resp.StatusCode)
	}
}

func TestNonLoopbackClientsAreRejected(t *testing.T) {
	server, _ := newTestServer(t, func(context.Context, string, string, string) (Accepted, error) {
		return Accepted{}, nil
	})
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	req.RemoteAddr = "203.0.113.5:4321"
	req.Header.Set("Authorization", "Bearer test-token-0123456789")
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", recorder.Code)
	}
	if !strings.Contains(recorder.Body.String(), "loopback") {
		t.Fatalf("body = %q", recorder.Body.String())
	}

	// The same request from loopback gets through the address check (the body
	// is then rejected by the MCP layer, not by the auth layer).
	loop := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
	loop.RemoteAddr = "127.0.0.1:4321"
	loop.Header.Set("Authorization", "Bearer test-token-0123456789")
	rec2 := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec2, loop)
	if rec2.Code == http.StatusForbidden || rec2.Code == http.StatusUnauthorized {
		t.Fatalf("loopback request was blocked: %d", rec2.Code)
	}
}

func TestNewRejectsNonLoopbackAddress(t *testing.T) {
	_, err := New(Options{
		Addr:   "0.0.0.0:8765",
		Accept: func(context.Context, string, string, string) (Accepted, error) { return Accepted{}, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "loopback") {
		t.Fatalf("expected a loopback error, got %v", err)
	}
}

func TestTokenFileIsWrittenWith0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permissions")
	}
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "mcp-token")
	server, err := New(Options{
		Addr:      "127.0.0.1:0",
		TokenPath: tokenPath,
		Accept: func(context.Context, string, string, string) (Accepted, error) {
			return Accepted{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	defer server.Close()

	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %04o, want 0600", info.Mode().Perm())
	}
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Token string `json:"token"`
		URL   string `json:"url"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("token file is not JSON: %v", err)
	}
	if doc.Token != server.Token() || !strings.Contains(doc.URL, "/t/"+server.Token()+"/mcp") {
		t.Fatalf("token file = %s", raw)
	}
	if !strings.HasPrefix(doc.URL, "http://127.0.0.1:") {
		t.Fatalf("URL must be loopback: %q", doc.URL)
	}
}

func TestListenLogDoesNotLeakTheToken(t *testing.T) {
	var logs []string
	server, err := New(Options{
		Addr:   "127.0.0.1:0",
		Token:  "a-very-secret-loopback-token",
		Accept: func(context.Context, string, string, string) (Accepted, error) { return Accepted{}, nil },
		Log: func(format string, args ...any) {
			logs = append(logs, fmt.Sprintf(format, args...))
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := server.Listen(); err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	for _, line := range logs {
		if strings.Contains(line, "a-very-secret-loopback-token") {
			t.Fatalf("token leaked into the log: %q", line)
		}
	}
}

func TestGeneratedTokensAreDistinct(t *testing.T) {
	a, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) < 32 {
		t.Fatalf("tokens a=%q b=%q", a, b)
	}
}
