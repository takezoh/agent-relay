package orca

import (
	"context"
	"errors"
	"fmt"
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

// Orca 1.4.286 reports a tool's source as "detail": the URL, or the command and
// its arguments joined by spaces (measured with `orca bot tools --json`). The
// leading environment assignment is not part of it.
func TestParseOwnToolsReadsOrcasDetail(t *testing.T) {
	command := StdioToolSource("/home/agent/.local/lib/agent-relay/relayd", "http://host.docker.internal:8765/t/a/mcp")
	shown := ShownSource(command)
	raw := []byte(`{"ok":true,"result":{"own":[{"name":"agent_relay","detail":"` + shown + `","remote":false}]}}`)
	own, err := ParseOwnTools(raw)
	if err != nil {
		t.Fatalf("ParseOwnTools: %v", err)
	}
	if len(own) != 1 || own[0] != (OwnTool{Name: "agent_relay", URL: shown}) {
		t.Fatalf("own = %+v", own)
	}
	if PlanTool(own, "agent_relay", command) != ToolKeep {
		t.Fatal("the registered command must read back as what Orca shows, so it is kept")
	}
	other := StdioToolSource("/home/agent/.local/lib/agent-relay/relayd", "http://host.docker.internal:8765/t/b/mcp")
	if PlanTool(own, "agent_relay", other) != ToolReplace {
		t.Fatal("a new token must change what Orca shows, so the registration is replaced")
	}
}

// The token moves from the arguments into the environment; the arguments keep
// the endpoint without it and the token's fingerprint.
func TestStdioToolSource(t *testing.T) {
	got := StdioToolSource("/opt/relayd", "http://host.docker.internal:8765/t/tok-1234/mcp")
	want := "AGENT_RELAY_MCP_TOKEN=tok-1234 /opt/relayd mcp-stdio --url http://host.docker.internal:8765/mcp --token-sha256 " + TokenFingerprint("tok-1234")
	if got != want {
		t.Fatalf("StdioToolSource = %q, want %q", got, want)
	}
	if shown := ShownSource(got); strings.Contains(shown, "tok-1234") || !strings.HasPrefix(shown, "/opt/relayd mcp-stdio") {
		t.Fatalf("Orca would show %q", shown)
	}
	if ShownSource("http://127.0.0.1:8765/t/a/mcp?x=1") != "http://127.0.0.1:8765/t/a/mcp?x=1" {
		t.Fatal("a URL is shown as is")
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

// stillClosing is Orca's answer to `bot tools --json` when the live Claude Code
// tool check did not stop in time (orcad's bots.tools.problems).
const stillClosing = `{"ok":false,"error":{"code":"runtime_error","message":"Claude Code tool check is still closing. Try again once it stops."}}`

const nameTaken = `{"ok":false,"error":{"code":"runtime_error","message":"toolNameTaken"},"data":{"botFailure":{"code":"toolNameTaken"}}}`

// checkFailing answers the listing with listing, and add/rm from the queue of
// answers in order.
func checkFailing(listing Result, listErr error, acts ...Result) func(context.Context, call) (Result, error) {
	return func(_ context.Context, c call) (Result, error) {
		if len(c.args) >= 3 && c.args[2] != "add" && c.args[2] != "rm" {
			return listing, listErr
		}
		next := acts[0]
		acts = acts[1:]
		return next, nil
	}
}

func TestListUnavailableOnlyForTheToolCheck(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"check still closing", &CLIError{Command: "bot tools", ExitCode: 1, Code: "runtime_error", Message: "Claude Code tool check is still closing."}, true},
		{"check outlived the CLI timeout", &TimeoutError{Timeout: 20}, true},
		{"orca not running", &CLIError{Command: "bot tools", ExitCode: 1, Code: "runtime_unavailable", Message: "x"}, false},
		{"refused argument", &CLIError{Command: "bot tools", ExitCode: 1, Code: "invalid_argument", Message: "x"}, false},
		{"unreadable output", errors.New("bot tools Developer: bot list failed (exit=1)"), false},
	}
	for _, tc := range cases {
		if got := ListUnavailable(tc.err); got != tc.want {
			t.Errorf("%s: ListUnavailable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// takenSentence is the Windows host's refusal for a taken name: the sentence
// only, with no structured code the adapter recognises.
const takenSentence = `{"ok":false,"error":{"code":"runtime_error","message":"This bot already has a tool named agent_relay."}}`

const noSuchTool = `{"ok":false,"error":{"code":"not_found","message":"This bot has no tool named agent_relay."}}`

// Without the list, the name is removed and then added, so a stale
// registration (an old URL and token) is replaced whatever words Orca uses.
func TestEnsureToolWithoutListRemovesThenAdds(t *testing.T) {
	var logs []string
	runner := &fakeRunner{onRun: checkFailing(Result{ExitCode: 1, Stdout: []byte(stillClosing)}, nil,
		jsonResult(`{"ok":true}`), jsonResult(`{"ok":true}`))}
	cli := newTestCLI(runner)
	cli.Log = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	if err := cli.EnsureTool(context.Background(), "ToolSmith", wantURL); err != nil {
		t.Fatalf("EnsureTool: %v", err)
	}
	assertArgs(t, runner.calls, [][]string{
		{"bot", "tools", "--bot", "ToolSmith", "--json"},
		{"bot", "tools", "rm", "agent_relay", "--bot", "ToolSmith", "--json"},
		{"bot", "tools", "add", wantURL, "--name", "agent_relay", "--bot", "ToolSmith", "--json"},
	})
	for _, line := range logs {
		if strings.Contains(strings.ToLower(line), "warning") {
			t.Fatalf("no warning may be logged: %q", line)
		}
	}
}

// No tool of that name yet: the remove fails, and the add alone decides.
func TestEnsureToolWithoutListAddsWhenNothingToRemove(t *testing.T) {
	runner := &fakeRunner{onRun: checkFailing(Result{ExitCode: 1, Stdout: []byte(stillClosing)}, nil,
		Result{ExitCode: 1, Stdout: []byte(noSuchTool)}, jsonResult(`{"ok":true}`))}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "ToolSmith", wantURL); err != nil {
		t.Fatalf("a failed remove of a missing tool must not fail the registration: %v", err)
	}
}

// The name is still taken after the remove (the Windows wording): an error that
// carries both answers.
func TestEnsureToolWithoutListFailsWhenOldRegistrationStays(t *testing.T) {
	runner := &fakeRunner{onRun: checkFailing(Result{ExitCode: 1, Stdout: []byte(stillClosing)}, nil,
		Result{ExitCode: 1, Stdout: []byte(`{"ok":false,"error":{"code":"runtime_error","message":"rm refused"}}`)},
		Result{ExitCode: 1, Stdout: []byte(takenSentence)})}
	cli := newTestCLI(runner)
	err := cli.EnsureTool(context.Background(), "ToolSmith", wantURL)
	if err == nil || !strings.Contains(err.Error(), "already has a tool named agent_relay") || !strings.Contains(err.Error(), "rm refused") {
		t.Fatalf("want the add's and the remove's refusal, got %v", err)
	}
}

func TestEnsureToolWithoutListWhenToolCheckTimesOut(t *testing.T) {
	runner := &fakeRunner{onRun: checkFailing(Result{}, context.DeadlineExceeded, jsonResult(`{"ok":true}`), jsonResult(`{"ok":true}`))}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "ToolSmith", wantURL); err != nil {
		t.Fatalf("EnsureTool: %v", err)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("want list, rm, add; got %+v", runner.calls)
	}
}

// The current CLI puts the structured code under error.data.
func TestToolNameTakenReadsErrorData(t *testing.T) {
	for _, raw := range []string{
		nameTaken,
		`{"ok":false,"error":{"code":"runtime_error","message":"This bot already has a tool named agent_relay.","data":{"botFailure":{"code":"toolNameTaken","params":{"name":"agent_relay"}}}}}`,
	} {
		envelope, err := ParseEnvelope([]byte(raw))
		if err != nil || !envelope.ToolNameTaken() {
			t.Fatalf("%s: taken = %v, err = %v", raw, envelope.ToolNameTaken(), err)
		}
	}
}

func TestEnsureToolStopsWhenOrcaIsNotRunning(t *testing.T) {
	runner := &fakeRunner{onRun: checkFailing(Result{ExitCode: 1, Stdout: []byte(`{"ok":false,"error":{"code":"runtime_unavailable","message":"Orca is not running"}}`)}, nil)}
	cli := newTestCLI(runner)
	err := cli.EnsureTool(context.Background(), "ToolSmith", wantURL)
	if !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("want ErrRuntimeUnavailable, got %v", err)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("no add may follow, got %+v", runner.calls)
	}
}
