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

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
)

const stdioBot = "c915bfa1-c423-4deb-96f3-3552d45f0222"

// localMCP serves the real Local MCP handler with one declared bot and returns
// the bot's endpoint and its token.
func localMCP(t *testing.T, call localmcp.CallFunc) (endpoint, token string) {
	return localMCPWithHandoff(t, call, "")
}

func localMCPWithHandoff(t *testing.T, call localmcp.CallFunc, handoffAgent string) (endpoint, token string) {
	t.Helper()
	tokens, err := localmcp.OpenTokens("")
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.Ensure([]string{stdioBot}); err != nil {
		t.Fatal(err)
	}
	tokens.SetActive([]string{stdioBot})
	server, err := localmcp.New(localmcp.Options{Addr: "127.0.0.1:0", Tokens: tokens, HandoffAgentID: handoffAgent})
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
	return stdioSessionWith(t, []string{"--url", endpoint}, "")
}

// stdioSessionWith starts mcp-stdio with these arguments and this
// AGENT_RELAY_MCP_TOKEN.
func stdioSessionWith(t *testing.T, args []string, envToken string) (*mcp.ClientSession, *bytes.Buffer, <-chan error) {
	t.Helper()
	toRelay, fromBot := io.Pipe()
	toBot, fromRelay := io.Pipe()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() {
		done <- runMCPStdio(args, envToken, toRelay, fromRelay, stderr)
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

func TestMCPStdioUsesTheDeclaredBotForHandoff(t *testing.T) {
	type call struct{ agent, op string }
	calls := make(chan call, 2)
	endpoint, token := localMCPWithHandoff(t, func(_ context.Context, agentID, op string, _ json.RawMessage) (json.RawMessage, error) {
		calls <- call{agentID, op}
		return json.RawMessage(`{"state":"pending"}`), nil
	}, stdioBot)
	base := strings.TrimSuffix(endpoint, "/t/"+token+"/mcp")
	session, _, _ := stdioSessionWith(t, []string{"--url", base + "/mcp", "--token-sha256", orca.TokenFingerprint(token)}, token)
	defer session.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, op := range []string{"allocate_handoff", "get_handoff_status"} {
		result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: op})
		if err != nil || result.IsError {
			t.Fatalf("%s: %v, %v", op, result, err)
		}
		if got := <-calls; got != (call{stdioBot, op}) {
			t.Fatalf("caller = %+v, want %s for %s", got, stdioBot, op)
		}
	}
}

func TestMCPStdioNeverPrintsTheToken(t *testing.T) {
	endpoint, token := localMCP(t, nil)
	wrong := strings.Replace(endpoint, token, token+"x", 1) // a token the server does not know
	toRelay, fromBot := io.Pipe()
	toBot, fromRelay := io.Pipe()
	stderr := &bytes.Buffer{}
	done := make(chan error, 1)
	go func() { done <- runMCPStdio([]string{"--url", wrong}, "", toRelay, fromRelay, stderr) }()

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
		err := runMCPStdio(args, "", io.NopCloser(strings.NewReader("")), nopWriteCloser{io.Discard}, io.Discard)
		if err == nil {
			t.Errorf("runMCPStdio(%q) = nil, want an error", args)
		}
	}
}

// The registration the daemon writes (orca.StdioToolSource): the token in the
// environment, the endpoint and the fingerprint in the arguments.
func TestMCPStdioTakesTheTokenFromTheEnvironment(t *testing.T) {
	var gotAgent string
	endpoint, token := localMCP(t, func(_ context.Context, agentID, _ string, _ json.RawMessage) (json.RawMessage, error) {
		gotAgent = agentID
		return json.RawMessage(`{"agents":[]}`), nil
	})
	base := strings.TrimSuffix(endpoint, "/t/"+token+"/mcp")
	source := orca.StdioToolSource("/opt/relayd", endpoint)
	words := strings.Fields(source)
	if words[0] != orca.StdioTokenEnv+"="+token || words[1] != "/opt/relayd" || words[2] != "mcp-stdio" {
		t.Fatalf("source = %q", source)
	}
	session, stderr, _ := stdioSessionWith(t, words[3:], token)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "list_agents", Arguments: map[string]any{}}); err != nil {
		t.Fatalf("tools/call: %v (stderr %q)", err, stderr.String())
	}
	if gotAgent != stdioBot {
		t.Fatalf("the call must be relayed for the token's bot, got %q", gotAgent)
	}
	if !strings.Contains(strings.Join(words[3:], " "), base+"/mcp --token-sha256 "+orca.TokenFingerprint(token)) {
		t.Fatalf("arguments = %q", words[3:])
	}
	_ = session.Close()
}

func TestStdioEndpointChecksTheTokenWithoutEchoingIt(t *testing.T) {
	const token = "tok-ABCDEFGH_12345678"
	u, got, err := stdioEndpoint("http://host.docker.internal:8765/mcp", " "+token+" ", orca.TokenFingerprint(token))
	if err != nil || got != token || u.String() != "http://host.docker.internal:8765/t/"+token+"/mcp" {
		t.Fatalf("stdioEndpoint = %v, %q, %v", u, got, err)
	}
	if _, got, err := stdioEndpoint("http://127.0.0.1:8765/t/old/mcp", "", ""); err != nil || got != "old" {
		t.Fatalf("a token in the path must still work: %q, %v", got, err)
	}
	for name, in := range map[string][3]string{
		"no token in env":   {"http://h:1/mcp", "", ""},
		"wrong fingerprint": {"http://h:1/mcp", token, "0000000000000000"},
		"other path":        {"http://h:1/other", token, ""},
	} {
		_, _, err := stdioEndpoint(in[0], in[1], in[2])
		if err == nil {
			t.Errorf("%s: want an error", name)
		} else if strings.Contains(err.Error(), token) {
			t.Errorf("%s: the error holds the token: %v", name, err)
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
