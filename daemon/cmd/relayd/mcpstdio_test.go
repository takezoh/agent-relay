package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
)

const stdioBot = "c915bfa1-c423-4deb-96f3-3552d45f0222"

// localMCP serves the real Local MCP handler with one declared bot and returns
// the bot's endpoint and its token.
func localMCP(t *testing.T, call localmcp.CallFunc) (endpoint, token string) {
	t.Helper()
	tokens, err := localmcp.OpenTokens("")
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.Ensure([]string{stdioBot}); err != nil {
		t.Fatal(err)
	}
	tokens.SetActive([]string{stdioBot})
	server, err := localmcp.New(localmcp.Options{Addr: "127.0.0.1:0", Tokens: tokens})
	if err != nil {
		t.Fatal(err)
	}
	server.SetCaller(call)
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(ts.Close)
	token, _ = tokens.Token(stdioBot)
	return ts.URL + "/t/" + token + "/mcp", token
}

// stdioSession starts `relayd mcp-stdio --url endpoint` on pipes and connects an
// MCP client to its stdio, the way a bot's agent does.
func stdioSession(t *testing.T, endpoint string) (*mcp.ClientSession, *bytes.Buffer, <-chan error) {
	t.Helper()
	toRelay, fromBot := io.Pipe()
	toBot, fromRelay := io.Pipe()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- runMCPStdio([]string{"--url", endpoint}, toRelay, fromRelay, stderr)
		_ = fromRelay.Close()
	}()
	client := mcp.NewClient(&mcp.Implementation{Name: "bot", Version: "0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.IOTransport{Reader: toBot, Writer: fromBot}, nil)
	if err != nil {
		t.Fatalf("Connect through mcp-stdio: %v (stderr %q)", err, stderr.String())
	}
	return session, stderr, done
}

func TestMCPStdioRelaysABotsCallsToTheLocalMCPServer(t *testing.T) {
	var gotAgent, gotOp string
	endpoint, _ := localMCP(t, func(_ context.Context, agentID, op string, _ json.RawMessage) (json.RawMessage, error) {
		gotAgent, gotOp = agentID, op
		return json.RawMessage(`{"agents":[]}`), nil
	})
	session, _, done := stdioSession(t, endpoint)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tools, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(tools.Tools) == 0 {
		t.Fatal("tools/list through mcp-stdio returned no tools")
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}})
	if err != nil {
		t.Fatalf("tools/call: %v", err)
	}
	if result.IsError {
		t.Fatalf("list_agents returned an error: %+v", result.Content)
	}
	if gotAgent != stdioBot || gotOp != "list_agents" {
		t.Fatalf("router call = (%q, %q), want the bot's own agent and list_agents", gotAgent, gotOp)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("mcp-stdio ended with %v, want nil once the bot closes stdin", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("mcp-stdio did not end after the bot closed stdin")
	}
}

func TestMCPStdioNeverPrintsTheToken(t *testing.T) {
	endpoint, token := localMCP(t, nil)
	wrong := strings.Replace(endpoint, token, token+"x", 1) // a token the server does not know
	toRelay, fromBot := io.Pipe()
	toBot, fromRelay := io.Pipe()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() { done <- runMCPStdio([]string{"--url", wrong}, toRelay, fromRelay, stderr) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "bot", Version: "0"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, connectErr := client.Connect(ctx, &mcp.IOTransport{Reader: toBot, Writer: fromBot}, nil)
	if connectErr == nil {
		t.Fatal("initialize with an unknown token must fail")
	}
	_ = fromBot.Close()
	var err error
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("mcp-stdio did not end after the server refused it")
	}
	for _, text := range []string{connectErr.Error(), stderr.String(), errText(err)} {
		if strings.Contains(text, token) {
			t.Fatalf("the token leaked: %q", text)
		}
	}
}

func TestMCPStdioRefusesAURLThatIsNotAnEndpoint(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"--url", "http://127.0.0.1:8765/mcp"},
		{"--url", "http://127.0.0.1:8765/t/abc/mcp", "extra"},
	} {
		err := runMCPStdio(args, io.NopCloser(strings.NewReader("")), nopWriteCloser{io.Discard}, io.Discard)
		if err == nil {
			t.Errorf("runMCPStdio(%q) = nil, want an error", args)
		}
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
