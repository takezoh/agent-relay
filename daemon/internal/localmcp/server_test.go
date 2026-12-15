package localmcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/protocol"
)

const (
	botA = "c915bfa1-c423-4deb-96f3-3552d45f0222"
	botB = "5b1f0c2e-8a77-4a1e-9a3f-2f6f0c9b7d11"
)

type recordedCall struct {
	agentID, op string
	args        json.RawMessage
}

func newTestServer(t *testing.T, call CallFunc) (*Server, *Tokens, *httptest.Server) {
	t.Helper()
	tokens, err := OpenTokens("")
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.Ensure([]string{botA, botB}); err != nil {
		t.Fatal(err)
	}
	tokens.SetActive([]string{botA, botB})
	server, err := New(Options{Addr: "127.0.0.1:0", Tokens: tokens})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	server.SetCaller(call)
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	return server, tokens, ts
}

func connect(t *testing.T, endpoint string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           &http.Client{Timeout: 10 * time.Second},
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

func endpointFor(t *testing.T, ts *httptest.Server, tokens *Tokens, agentID string) string {
	t.Helper()
	token, ok := tokens.Token(agentID)
	if !ok {
		t.Fatalf("no token for %s", agentID)
	}
	return ts.URL + "/t/" + token + "/mcp"
}

func mustTools(t *testing.T) []protocol.Tool {
	t.Helper()
	tools, err := protocol.Tools()
	if err != nil {
		t.Fatal(err)
	}
	return tools
}

func TestToolsListServesProtocolTools(t *testing.T) {
	_, tokens, ts := newTestServer(t, func(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	session := connect(t, endpointFor(t, ts, tokens, botA))
	listed, err := session.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range listed.Tools {
		names = append(names, tool.Name)
	}
	// The bot never lists its own inbox (the device reads it) and never sees an
	// op the device calls for itself.
	want := slices.DeleteFunc(protocol.ToolNames(), func(name string) bool {
		if protocol.IsHandoffTool(name) || name == "list_messages" {
			return true
		}
		for _, tool := range mustTools(t) {
			if tool.Name == name {
				return tool.DeviceOnly
			}
		}
		return false
	})
	slices.Sort(names)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v", names, want)
	}
}

// The token in the URL names the calling Agent: the same tool call from two
// bots reaches the router as two different agent_ids.
func TestToolCallsAreRelayedForTheBotThatMadeThem(t *testing.T) {
	calls := make(chan recordedCall, 4)
	_, tokens, ts := newTestServer(t, func(_ context.Context, agentID, op string, args json.RawMessage) (json.RawMessage, error) {
		calls <- recordedCall{agentID, op, args}
		return json.RawMessage(`{"message":{"message_id":"msg_0123456789ab","state":"delivered"},"idempotent_replay":false}`), nil
	})
	for _, bot := range []string{botA, botB} {
		session := connect(t, endpointFor(t, ts, tokens, bot))
		result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
			Name:      "send_message",
			Arguments: map[string]any{"to": "cf:remote-mcp/muse", "body": "done", "reply_to": "msg_0123456789ab"},
		})
		if err != nil || result.IsError {
			t.Fatalf("CallTool: %v %+v", err, result)
		}
		got := <-calls
		if got.agentID != bot || got.op != "send_message" || !strings.Contains(string(got.args), `"to":"cf:remote-mcp/muse"`) {
			t.Fatalf("relayed = %+v", got)
		}
		structured, _ := json.Marshal(result.StructuredContent)
		if !strings.Contains(string(structured), `"message_id":"msg_0123456789ab"`) {
			t.Fatalf("structured = %s", structured)
		}
	}
}

// hostRewriter sends every request with another Host header, as a sandbox
// VM's bridge does when it reaches the host as host.docker.internal.
type hostRewriter struct{ host string }

func (h hostRewriter) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Host = h.host
	return http.DefaultTransport.RoundTrip(r)
}

// A VM bot's bridge connects to the loopback listener with a Host header
// that names the host from inside the VM; the bot's token admits it.
func TestABridgeFromASandboxVMIsServedDespiteItsHostHeader(t *testing.T) {
	_, tokens, ts := newTestServer(t, func(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpointFor(t, ts, tokens, botA),
		HTTPClient:           &http.Client{Timeout: 10 * time.Second, Transport: hostRewriter{"host.docker.internal:8765"}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if err != nil {
		t.Fatalf("Connect with Host host.docker.internal: %v", err)
	}
	defer session.Close()
	if _, err := session.ListTools(ctx, nil); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
}

func TestRouterRefusalsAreToolErrors(t *testing.T) {
	_, tokens, ts := newTestServer(t, func(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
		return nil, &contract.CallError{Code: "device_unreachable", Message: "gone", Status: 404}
	})
	session := connect(t, endpointFor(t, ts, tokens, botA))
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "send_message",
		Arguments: map[string]any{"to": "ws:x/y", "body": "hi"},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !result.IsError {
		t.Fatalf("a refusal must be a tool error: %+v", result)
	}
	text := result.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "device_unreachable") {
		t.Fatalf("error text = %s", text)
	}
}

func TestWithoutACallerTheToolSaysTheRelayIsNotConnected(t *testing.T) {
	_, tokens, ts := newTestServer(t, nil)
	session := connect(t, endpointFor(t, ts, tokens, botA))
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}})
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "relay_not_connected") {
		t.Fatalf("result = %+v err = %v", result, err)
	}
}

func TestOnlyADeclaredBotsTokenIsAccepted(t *testing.T) {
	_, tokens, ts := newTestServer(t, func(context.Context, string, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	post := func(path string, header string) int {
		req, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	token, _ := tokens.Token(botA)
	if got := post("/t/"+token+"/mcp", ""); got != http.StatusOK {
		t.Fatalf("path token: %d", got)
	}
	if got := post("/mcp", "Bearer "+token); got != http.StatusOK {
		t.Fatalf("bearer token: %d", got)
	}
	if got := post("/t/wrong/mcp", ""); got != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", got)
	}
	tokens.SetActive([]string{botB}) // botA left the snapshot
	if got := post("/t/"+token+"/mcp", ""); got != http.StatusUnauthorized {
		t.Fatalf("an undeclared bot's token must stop working: %d", got)
	}
}

// A bot of the snapshot whose registration is in progress is admitted: its
// token completes the MCP handshake (Orca's `bot tools add` probes with an
// initialize and refuses the tool on a 401), but it may not call a tool until
// it is declared. A bot outside the snapshot gets nothing.
func TestAnAdmittedBotHandshakesButCannotCallUntilDeclared(t *testing.T) {
	var calls []string
	_, tokens, ts := newTestServer(t, func(_ context.Context, agentID, op string, _ json.RawMessage) (json.RawMessage, error) {
		calls = append(calls, agentID+" "+op)
		return json.RawMessage(`{}`), nil
	})
	tokens.SetActive(nil)
	tokens.Admit([]string{botA})

	session := connect(t, endpointFor(t, ts, tokens, botA))
	result, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}})
	if err != nil || !result.IsError || !strings.Contains(result.Content[0].(*mcp.TextContent).Text, "agent_not_declared") {
		t.Fatalf("an admitted bot's call must be refused: %+v %v", result, err)
	}
	if len(calls) != 0 {
		t.Fatalf("nothing may reach the router: %v", calls)
	}

	tokens.SetActive([]string{botA})
	result, err = session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}})
	if err != nil || result.IsError || len(calls) != 1 {
		t.Fatalf("a declared bot's call must be relayed: %+v %v %v", result, err, calls)
	}

	tokenB, _ := tokens.Token(botB)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/t/"+tokenB+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"Orca","version":"1"}}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a bot neither admitted nor declared must get 401, got %d", resp.StatusCode)
	}
}

func TestURLForChangesOnlyTheHostAndCarriesTheBotsToken(t *testing.T) {
	tokens, _ := OpenTokens("")
	_ = tokens.Ensure([]string{botA})
	s, err := New(Options{Addr: "127.0.0.1:8765", Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	token, _ := tokens.Token(botA)
	if got, _ := s.URLFor(LoopbackHost, botA); got != "http://127.0.0.1:8765/t/"+token+"/mcp" {
		t.Fatalf("URLFor = %q", got)
	}
	if got, _ := s.URLFor("host.docker.internal", botA); got != "http://host.docker.internal:8765/t/"+token+"/mcp" {
		t.Fatalf("URLFor = %q", got)
	}
	if _, ok := s.URLFor(LoopbackHost, botB); ok {
		t.Fatal("a bot without a token has no URL")
	}
}

func TestNewRejectsNonLoopbackAddress(t *testing.T) {
	tokens, _ := OpenTokens("")
	if _, err := New(Options{Addr: "0.0.0.0:8765", Tokens: tokens}); err == nil || !strings.Contains(err.Error(), "not loopback") {
		t.Fatalf("want a loopback refusal, got %v", err)
	}
}

func TestNonLoopbackClientsAreRejected(t *testing.T) {
	tokens, _ := OpenTokens("")
	server, err := New(Options{Addr: "127.0.0.1:0", Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.RemoteAddr = "192.0.2.10:5555"
	rec := httptest.NewRecorder()
	server.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d", rec.Code)
	}
}

// Tokens survive a restart (the URL registered in Orca stays valid) and the
// file is private.
func TestTokensPersistAcrossRestartsWith0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent-tokens.json")
	first, err := OpenTokens(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Ensure([]string{botA}); err != nil {
		t.Fatal(err)
	}
	token, _ := first.Token(botA)
	second, err := OpenTokens(path)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := second.Token(botA); again != token {
		t.Fatalf("token changed across a restart: %q != %q", again, token)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o", info.Mode().Perm())
		}
	}
	if a, b := mustToken(t), mustToken(t); a == b {
		t.Fatal("generated tokens must differ")
	}
}

func mustToken(t *testing.T) string {
	t.Helper()
	token, err := NewToken()
	if err != nil {
		t.Fatal(err)
	}
	return token
}
