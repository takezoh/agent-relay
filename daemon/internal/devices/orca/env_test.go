package orca

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The daemon runs inside an Orca agent session. Inheriting that session is what
// made the CLI refuse the daemon's sends with `consumer_fenced`, so the child
// environment is part of the adapter's contract (design 2.1).

func TestSanitizeEnvDropsTheSessionVariables(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"ORCA_AGENT_SESSION_ID=orca_session_id:abc",
		"orca_terminal_handle=term_1", // Windows-style spelling
		"ORCA_CHAT_SCRATCH_DIR=/tmp/chat",
		"ORCA_SOMETHING_ELSE=keep", // not a session variable
		"HOME=/home/agent",
	}
	got := SanitizeEnv(env)
	joined := strings.Join(got, "\n")
	for _, dropped := range SessionEnv {
		if strings.Contains(strings.ToUpper(joined), strings.ToUpper(dropped)+"=") {
			t.Fatalf("%s survived: %v", dropped, got)
		}
	}
	if !strings.Contains(joined, "PATH=/usr/bin") || !strings.Contains(joined, "HOME=/home/agent") {
		t.Fatalf("the rest of the environment must survive: %v", got)
	}
	if !strings.Contains(joined, "ORCA_SOMETHING_ELSE=keep") {
		t.Fatalf("only the known session variables are dropped: %v", got)
	}
}

func TestSanitizeEnvAllDropsTheWholeNamespace(t *testing.T) {
	got := SanitizeEnvAll([]string{
		"PATH=/usr/bin",
		"ORCA_AGENT_SESSION_ID=abc",
		"ORCA_UNLISTED=1",
		"CF_ACCESS_CLIENT_ID=keep",
	})
	joined := strings.Join(got, "\n")
	if strings.Contains(strings.ToUpper(joined), "ORCA_") {
		t.Fatalf("an ORCA_* variable survived: %v", got)
	}
	if !strings.Contains(joined, "PATH=/usr/bin") || !strings.Contains(joined, "CF_ACCESS_CLIENT_ID=keep") {
		t.Fatalf("the rest of the environment must survive: %v", got)
	}
}

// The real runner (not just the helper) hands the sanitised environment to the
// process, which is the property that matters.
func TestExecRunnerInheritsTheAgentSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "print-env")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
printf 'session=%s terminal=%s scratch=%s home=%s' \
  "$ORCA_AGENT_SESSION_ID" "$ORCA_TERMINAL_HANDLE" "$ORCA_CHAT_SCRATCH_DIR" "$HOME"
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ORCA_AGENT_SESSION_ID", "orca_session_id:abc")
	t.Setenv("ORCA_TERMINAL_HANDLE", "term_1")
	t.Setenv("ORCA_CHAT_SCRATCH_DIR", "/tmp/chat")
	t.Setenv("HOME", "/home/agent")

	res, err := ExecRunner{}.Run(context.Background(), script, nil, nil)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	out := string(res.Stdout)
	if !strings.Contains(out, "session=orca_session_id:abc terminal=term_1 scratch=/tmp/chat home=/home/agent") {
		t.Fatalf("the child did not inherit the daemon's Orca session: %q", out)
	}

	// A call with an explicit environment (the one fence retry) is passed as is.
	res, err = ExecRunner{}.RunEnv(context.Background(), script, nil, nil,
		[]string{"HOME=/home/agent", "ORCA_TERMINAL_HANDLE=x"})
	if err != nil {
		t.Fatalf("run env: %v", err)
	}
	if !strings.Contains(string(res.Stdout), "terminal=x") {
		t.Fatalf("RunEnv must pass its environment through: %q", res.Stdout)
	}
}

func TestClassifyReasonNamesTheMeasuredRefusals(t *testing.T) {
	cases := []struct {
		code, message string
		want          Reason
	}{
		{"no_active_sender_terminal", "pass --from", ReasonNoActiveSenderTerminal},
		{"", "no_active_sender_terminal: no active sender terminal", ReasonNoActiveSenderTerminal},
		{"consumer_fenced", "consumer fenced", ReasonConsumerFenced},
		{"runtime_error", "Consumer fencing rejected this caller", ReasonConsumerFenced},
		{"runtime_error", "There is no bot named X on this computer. Developer is on orca.sbx: use --on orca.sbx", ReasonOnRequired},
		{"runtime_error", "there is no bot with that id on this computer", ReasonNotFound},
		{"runtime_error", "unknown bot", ReasonNotFound},
		{"already_in_chat", "already in that chat", ReasonRefused},
		{"", "", ReasonRefused},
	}
	for _, c := range cases {
		if got := ClassifyReason(c.code, c.message); got != c.want {
			t.Fatalf("ClassifyReason(%q, %q) = %q, want %q", c.code, c.message, got, c.want)
		}
	}
}

// The typed reason becomes the nack code when Orca only said `runtime_error`:
// that is the only value an operator can act on.
func TestTypedReasonBecomesTheCode(t *testing.T) {
	runner := &fakeRunner{result: Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"runtime_error","message":"There is no bot named X on this computer. Developer is on orca.sbx: use --on orca.sbx"}}`),
		ExitCode: 1,
	}}
	cli := newTestCLI(runner)
	cli.Timeout = time.Second
	// The refusal is retried once with the named server; make that retry fail
	// too so the reported error is checked.
	runner.onRun = func(_ context.Context, c call) (Result, error) {
		if len(c.args) > 0 && c.args[0] == "bot" {
			return jsonResult(`{"ok":true,"result":{"bots":[]}}`), nil
		}
		return refusal("There is no bot named X on this computer. Developer is on orca.sbx: use --on orca.sbx"), nil
	}
	_, err := cli.Send(context.Background(), hostTestBot, "s", "b")
	var sendErr *SendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("want *SendError, got %v", err)
	}
	if sendErr.Reason != ReasonOnRequired || sendErr.Code != string(ReasonOnRequired) {
		t.Fatalf("reason = %q, code = %q", sendErr.Reason, sendErr.Code)
	}
}
