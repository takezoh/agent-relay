package orca

import (
	"context"
	"strings"
	"testing"
)

const (
	wantURL  = "http://127.0.0.1:8765/t/new-token/mcp"
	oldURL   = "http://127.0.0.1:8765/t/old-token/mcp"
	toolName = "agent_relay"
)

// toolRunner answers `bot tools --bot ...` with listJSON and `bot tools add` or
// `bot tools rm` with actJSON and actExit. It is the answer per argv that the
// two-step EnsureTool needs.
func toolRunner(listJSON, actJSON string, actExit int) func(context.Context, call) (Result, error) {
	return func(_ context.Context, c call) (Result, error) {
		if len(c.args) >= 3 && c.args[0] == "bot" && c.args[1] == "tools" && c.args[2] != "add" && c.args[2] != "rm" {
			return jsonResult(listJSON), nil
		}
		return Result{Stdout: []byte(actJSON), ExitCode: actExit}, nil
	}
}

func assertArgs(t *testing.T, calls []call, want [][]string) {
	t.Helper()
	if len(calls) != len(want) {
		t.Fatalf("got %d calls, want %d: %+v", len(calls), len(want), calls)
	}
	for i := range want {
		if strings.Join(calls[i].args, "\x00") != strings.Join(want[i], "\x00") {
			t.Fatalf("call %d argv mismatch\n got: %q\nwant: %q", i, calls[i].args, want[i])
		}
	}
}

func TestPlanToolDecisions(t *testing.T) {
	own := []OwnTool{{Name: toolName, URL: oldURL}, {Name: "other", URL: wantURL}}
	cases := []struct {
		name string
		own  []OwnTool
		url  string
		want ToolAction
	}{
		{"same URL is kept", []OwnTool{{Name: toolName, URL: wantURL}}, wantURL, ToolKeep},
		{"other URL is replaced", own, wantURL, ToolReplace},
		{"missing name is added", []OwnTool{{Name: "other", URL: wantURL}}, wantURL, ToolAdd},
		{"empty list is added", nil, wantURL, ToolAdd},
		{"unreadable URL is replaced", []OwnTool{{Name: toolName}}, wantURL, ToolReplace},
	}
	for _, tc := range cases {
		if got := PlanTool(tc.own, toolName, tc.url); got != tc.want {
			t.Errorf("%s: PlanTool = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestParseOwnToolsReadsOnlyOwnTools(t *testing.T) {
	raw := []byte(`{"ok":true,"result":{
		"own":[{"name":"agent_relay","url":"http://127.0.0.1:1/t/a/mcp"},{"name":"ep","endpoint":"http://x/mcp"}],
		"inherited":[{"name":"lsp","url":"http://ignored"}]}}`)
	own, err := ParseOwnTools(raw)
	if err != nil {
		t.Fatalf("ParseOwnTools: %v", err)
	}
	if len(own) != 2 || own[0] != (OwnTool{Name: "agent_relay", URL: "http://127.0.0.1:1/t/a/mcp"}) || own[1] != (OwnTool{Name: "ep", URL: "http://x/mcp"}) {
		t.Fatalf("own = %+v", own)
	}
}

func TestParseOwnToolsRefusalIsError(t *testing.T) {
	_, err := ParseOwnTools([]byte(`{"ok":false,"error":{"code":"invalid_argument","message":"Name the bot with --bot"}}`))
	if err == nil || !strings.Contains(err.Error(), "Name the bot") {
		t.Fatalf("refusal must be an error with Orca's message: %v", err)
	}
}

func TestEnsureToolKeepsRegistrationAtSameURL(t *testing.T) {
	runner := &fakeRunner{onRun: toolRunner(
		`{"ok":true,"result":{"own":[{"name":"agent_relay","url":"`+wantURL+`"}]}}`, `{"ok":true}`, 0)}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "Developer", wantURL); err != nil {
		t.Fatalf("EnsureTool: %v", err)
	}
	assertArgs(t, runner.calls, [][]string{{"bot", "tools", "--bot", "Developer", "--json"}})
}

func TestEnsureToolReplacesStaleURL(t *testing.T) {
	runner := &fakeRunner{onRun: toolRunner(
		`{"ok":true,"result":{"own":[{"name":"agent_relay","url":"`+oldURL+`"}]}}`, `{"ok":true}`, 0)}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "Developer", wantURL); err != nil {
		t.Fatalf("EnsureTool: %v", err)
	}
	assertArgs(t, runner.calls, [][]string{
		{"bot", "tools", "--bot", "Developer", "--json"},
		{"bot", "tools", "rm", "agent_relay", "--bot", "Developer", "--json"},
		{"bot", "tools", "add", wantURL, "--name", "agent_relay", "--bot", "Developer", "--json"},
	})
}

// After a removal, toolNameTaken means the stale registration is still there.
// That must not be reported as success.
func TestEnsureToolReplaceFailsWhenOldRegistrationStays(t *testing.T) {
	runner := &fakeRunner{onRun: func(ctx context.Context, c call) (Result, error) {
		switch {
		case len(c.args) >= 3 && c.args[2] == "rm":
			return jsonResult(`{"ok":true}`), nil
		case len(c.args) >= 3 && c.args[2] == "add":
			return Result{ExitCode: 1, Stdout: []byte(`{"ok":false,"error":{"code":"runtime_error","message":"toolNameTaken"},"data":{"botFailure":{"code":"toolNameTaken"}}}`)}, nil
		}
		return jsonResult(`{"ok":true,"result":{"own":[{"name":"agent_relay","url":"` + oldURL + `"}]}}`), nil
	}}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "Developer", wantURL); err == nil {
		t.Fatal("a stale registration that survives the replace must be an error")
	}
}

// A list that was stale (the tool appeared between the two calls) is not a
// failure when the add says toolNameTaken.
func TestEnsureToolAddRaceCountsAsRegistered(t *testing.T) {
	runner := &fakeRunner{onRun: toolRunner(`{"ok":true,"result":{"own":[]}}`,
		`{"ok":false,"error":{"code":"runtime_error","message":"toolNameTaken"},"data":{"botFailure":{"code":"toolNameTaken"}}}`, 1)}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "Developer", wantURL); err != nil {
		t.Fatalf("toolNameTaken on add must count as registered: %v", err)
	}
}

func TestEnsureToolListFailureIsAnError(t *testing.T) {
	runner := &fakeRunner{result: Result{ExitCode: 1, Stderr: []byte("bot list failed\n")}}
	cli := newTestCLI(runner)
	err := cli.EnsureTool(context.Background(), "Developer", wantURL)
	if err == nil || !strings.Contains(err.Error(), "bot list failed") {
		t.Fatalf("an unreadable tool list must fail the call, not register blindly: %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("no add or rm may follow a failed list, got %d calls", len(runner.calls))
	}
}
