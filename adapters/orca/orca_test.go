package orca

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type call struct {
	bin   string
	args  []string
	stdin string
}

type fakeRunner struct {
	calls  []call
	result Result
	err    error
	onRun  func(ctx context.Context, c call) (Result, error)
}

func (f *fakeRunner) Run(ctx context.Context, bin string, args []string, stdin []byte) (Result, error) {
	c := call{bin: bin, args: append([]string(nil), args...), stdin: string(stdin)}
	f.calls = append(f.calls, c)
	if f.onRun != nil {
		return f.onRun(ctx, c)
	}
	return f.result, f.err
}

func newTestCLI(runner Runner) *OrcaCliAdapter {
	cli := New("orca")
	cli.Runner = runner
	cli.Timeout = time.Second
	return cli
}

func jsonResult(stdout string) Result { return Result{Stdout: []byte(stdout)} }

func TestSendArgsUsesArgvAndStdin(t *testing.T) {
	cli := newTestCLI(&fakeRunner{})
	body := "line one\nline two; rm -rf / && echo \"quoted\"\n"
	args, err := cli.SendArgs(SendRequest{
		BotUUID: "c915bfa1-c423-4deb-96f3-3552d45f0222",
		Subject: "CI is red",
		Body:    body,
	})
	if err != nil {
		t.Fatalf("SendArgs: %v", err)
	}
	want := []string{
		"orchestration", "send",
		"--to", "bot:c915bfa1-c423-4deb-96f3-3552d45f0222",
		"--type", "question",
		"--subject", "CI is red",
		"--body-file", "-",
		"--json",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", args, want)
	}
	for _, arg := range args {
		if strings.Contains(arg, "rm -rf") || strings.Contains(arg, "\n") {
			t.Fatalf("body leaked into argv: %q", arg)
		}
	}
	if args[0] == "-c" || args[0] == "/bin/sh" {
		t.Fatalf("CLI must not run through a shell: %q", args)
	}
}

func TestSendArgsSelfBotGetsChatNew(t *testing.T) {
	cli := newTestCLI(&fakeRunner{})
	const self = "c915bfa1-c423-4deb-96f3-3552d45f0222"
	cli.SelfBotID = strings.ToUpper(self)
	args, err := cli.SendArgs(SendRequest{BotUUID: self, Subject: "s", Body: "b"})
	if err != nil {
		t.Fatalf("SendArgs: %v", err)
	}
	if !containsSeq(args, []string{"--chat", "new"}) {
		t.Fatalf("expected --chat new for the daemon's own bot: %q", args)
	}

	other, err := cli.SendArgs(SendRequest{BotUUID: "00000000-0000-0000-0000-000000000001", Subject: "s", Body: "b"})
	if err != nil {
		t.Fatalf("SendArgs: %v", err)
	}
	if containsSeq(other, []string{"--chat", "new"}) {
		t.Fatalf("did not expect --chat new for another bot: %q", other)
	}
}

func TestSendArgsRejectsUnsafeRecipientAndEmptyBody(t *testing.T) {
	cli := newTestCLI(&fakeRunner{})
	if _, err := cli.SendArgs(SendRequest{BotUUID: "Developer", Body: "b"}); !errors.Is(err, ErrUnsafeRecipient) {
		t.Fatalf("name recipient must be rejected: %v", err)
	}
	if _, err := cli.SendArgs(SendRequest{BotUUID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Body: "   "}); !errors.Is(err, ErrEmptyBody) {
		t.Fatalf("empty body must be rejected: %v", err)
	}
	// A malicious bot id must never reach the CLI.
	if _, err := cli.SendArgs(SendRequest{BotUUID: "bot:1; rm -rf /", Body: "b"}); !errors.Is(err, ErrUnsafeRecipient) {
		t.Fatalf("injection attempt must be rejected: %v", err)
	}
}

func TestSendParsesMessageID(t *testing.T) {
	runner := &fakeRunner{result: jsonResult(`{"ok":true,"result":{"messageId":"msg_0219ae473770","next":"Bot answers"}}`)}
	cli := newTestCLI(runner)
	// No discovery call in this test: the send itself is what is being checked.
	cli.rememberHost(hostKey("c915bfa1-c423-4deb-96f3-3552d45f0222"), "")
	id, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "subject", "body")
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id != "msg_0219ae473770" {
		t.Fatalf("messageId = %q", id)
	}
	if len(runner.calls) != 1 {
		t.Fatalf("expected one CLI call, got %d", len(runner.calls))
	}
	if runner.calls[0].stdin != "body" {
		t.Fatalf("body must go through stdin, got %q", runner.calls[0].stdin)
	}
}

func TestSendWarningsBeforeJSONAreSkipped(t *testing.T) {
	runner := &fakeRunner{result: jsonResult("warning: something\n{\"ok\":true,\"result\":{\"messageId\":\"msg_1\"}}\n")}
	cli := newTestCLI(runner)
	id, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "s", "b")
	if err != nil || id != "msg_1" {
		t.Fatalf("id=%q err=%v", id, err)
	}
}

func TestSendRefusedIsDefinite(t *testing.T) {
	runner := &fakeRunner{result: Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"already_in_chat","message":"already in that chat"}}`),
		ExitCode: 1,
	}}
	cli := newTestCLI(runner)
	_, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "s", "b")
	if err == nil {
		t.Fatal("expected an error")
	}
	var sendErr *SendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("expected *SendError, got %T", err)
	}
	if sendErr.Outcome != OutcomeRefused {
		t.Fatalf("outcome = %v, want refused", sendErr.Outcome)
	}
	if sendErr.Code != "already_in_chat" {
		t.Fatalf("code = %q", sendErr.Code)
	}
	if !sendErr.Retryable {
		t.Fatal("a definite refusal is safe to retry")
	}
}

func TestSendTimeoutIsUnknown(t *testing.T) {
	runner := &fakeRunner{onRun: func(ctx context.Context, _ call) (Result, error) {
		<-ctx.Done()
		return Result{}, ctx.Err()
	}}
	cli := newTestCLI(runner)
	cli.SendTimeout = 20 * time.Millisecond
	_, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "s", "b")
	var sendErr *SendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("expected *SendError, got %v", err)
	}
	if sendErr.Outcome != OutcomeUnknown {
		t.Fatalf("timeout must be unknown (it may have been sent), got %v", sendErr.Outcome)
	}
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout in the chain: %v", err)
	}
	if sendErr.Retryable {
		t.Fatal("an unknown outcome must not be retried automatically")
	}
}

func TestSendNonZeroExitWithoutErrorIsUnknown(t *testing.T) {
	runner := &fakeRunner{result: Result{Stdout: []byte("boom\n"), Stderr: []byte("kaboom\n"), ExitCode: 2}}
	cli := newTestCLI(runner)
	_, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "s", "b")
	var sendErr *SendError
	if !errors.As(err, &sendErr) || sendErr.Outcome != OutcomeUnknown {
		t.Fatalf("want unknown outcome, got %v", err)
	}
	if sendErr.ExitCode != 2 {
		t.Fatalf("exit code = %d", sendErr.ExitCode)
	}
}

func TestSendNonZeroExitWithJSONErrorIsRefused(t *testing.T) {
	runner := &fakeRunner{result: Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"no_active_sender_terminal","message":"pass --from"}}`),
		ExitCode: 1,
	}}
	cli := newTestCLI(runner)
	_, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "s", "b")
	var sendErr *SendError
	if !errors.As(err, &sendErr) || sendErr.Outcome != OutcomeRefused {
		t.Fatalf("want refused, got %v", err)
	}
	if sendErr.Code != "no_active_sender_terminal" {
		t.Fatalf("code = %q", sendErr.Code)
	}
}

func TestSendStartFailureIsRefused(t *testing.T) {
	runner := &fakeRunner{err: errors.New("exec: \"orca\": executable file not found in $PATH")}
	cli := newTestCLI(runner)
	_, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", "s", "b")
	var sendErr *SendError
	if !errors.As(err, &sendErr) || sendErr.Outcome != OutcomeRefused {
		t.Fatalf("a process that never started cannot have sent anything: %v", err)
	}
}

func TestBotListParsing(t *testing.T) {
	raw := []byte(`{"ok":true,"result":{"bots":[
		{"id":"c915bfa1-c423-4deb-96f3-3552d45f0222","name":"Developer","agent":"pi","paused":false,"specialty":"code"},
		{"id":"11111111-2222-3333-4444-555555555555","name":"QA","paused":true},
		{"name":"broken row without id"}
	]}}`)
	bots, err := ParseBotList(raw)
	if err != nil {
		t.Fatalf("ParseBotList: %v", err)
	}
	if len(bots) != 2 {
		t.Fatalf("expected 2 usable bots, got %d: %+v", len(bots), bots)
	}
	if bots[0].Name != "Developer" || bots[0].ID != "c915bfa1-c423-4deb-96f3-3552d45f0222" || bots[0].Specialty != "code" {
		t.Fatalf("first bot = %+v", bots[0])
	}
	if !bots[1].Paused {
		t.Fatalf("paused flag lost: %+v", bots[1])
	}
}

func TestBotListRejectsNonJSON(t *testing.T) {
	if _, err := ParseBotList([]byte("not json")); err == nil {
		t.Fatal("expected an error")
	}
}

func TestEnsureToolTreatsToolNameTakenAsSuccess(t *testing.T) {
	runner := &fakeRunner{result: Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"runtime_error","message":"toolNameTaken"},"data":{"botFailure":{"code":"toolNameTaken"}}}`),
		ExitCode: 1,
	}}
	cli := newTestCLI(runner)
	cli.ToolName = "agent_relay"
	if err := cli.EnsureTool(context.Background(), "Developer", "http://127.0.0.1:8765/t/tok/mcp"); err != nil {
		t.Fatalf("toolNameTaken must count as registered: %v", err)
	}
	want := []string{"bot", "tools", "add", "http://127.0.0.1:8765/t/tok/mcp", "--name", "agent_relay", "--bot", "Developer", "--json"}
	if strings.Join(runner.calls[0].args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv mismatch\n got: %q\nwant: %q", runner.calls[0].args, want)
	}
}

func TestEnsureToolOtherErrorFails(t *testing.T) {
	runner := &fakeRunner{result: Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"runtime_error","message":"Can't reach this app."}}`),
		ExitCode: 1,
	}}
	cli := newTestCLI(runner)
	err := cli.EnsureTool(context.Background(), "Developer", "http://127.0.0.1:1/mcp")
	if err == nil {
		t.Fatal("expected an error")
	}
	if !strings.Contains(err.Error(), "Can't reach this app.") {
		t.Fatalf("error should carry Orca's message: %v", err)
	}
}

func TestEnsureToolSuccess(t *testing.T) {
	runner := &fakeRunner{result: jsonResult(`{"ok":true,"result":{"tool":{"name":"agent_relay","remote":true}}}`)}
	cli := newTestCLI(runner)
	if err := cli.EnsureTool(context.Background(), "Developer", "http://127.0.0.1:8765/mcp"); err != nil {
		t.Fatalf("EnsureTool: %v", err)
	}
}

func TestParseMailFindsRequestID(t *testing.T) {
	raw := []byte(`{"ok":true,"result":{"messages":[
		{"id":"msg_5d74b9d681cb","body":"the answer","from_handle":"orca_session_id:abc","payload":{"requestId":"msg_0219ae473770","botAnswer":true}},
		{"id":"msg_other","body":"unrelated","payload":"{\"requestId\":\"msg_ffff\"}"},
		{"id":"msg_none","body":"no payload"}
	]}}`)
	mail, err := ParseMail(raw)
	if err != nil {
		t.Fatalf("ParseMail: %v", err)
	}
	if len(mail) != 3 {
		t.Fatalf("got %d rows", len(mail))
	}
	if mail[0].RequestID != "msg_0219ae473770" || mail[0].Body != "the answer" || mail[0].FromHandle != "orca_session_id:abc" {
		t.Fatalf("first row = %+v", mail[0])
	}
	if mail[1].RequestID != "msg_ffff" {
		t.Fatalf("string payload not decoded: %+v", mail[1])
	}
	if mail[2].RequestID != "" {
		t.Fatalf("row without payload = %+v", mail[2])
	}
}

func TestVersion(t *testing.T) {
	runner := &fakeRunner{result: jsonResult("1.4.286\n")}
	cli := newTestCLI(runner)
	got, err := cli.Version(context.Background())
	if err != nil || got != "1.4.286" {
		t.Fatalf("version = %q err = %v", got, err)
	}
}

// TestExecRunnerNeverUsesAShell runs a real script through the real runner and
// checks that shell metacharacters in the body and subject stay literal.
func TestExecRunnerNeverUsesAShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-orca")
	if err := os.WriteFile(script, []byte(`#!/bin/sh
: > "$FAKE_OUT/args"
for a in "$@"; do printf '%s\n' "$a" >> "$FAKE_OUT/args"; done
cat > "$FAKE_OUT/stdin"
printf '{"ok":true,"result":{"messageId":"msg_script"}}\n'
`), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_OUT", dir)

	cli := &OrcaCliAdapter{Bin: script, Runner: ExecRunner{}, Timeout: 10 * time.Second, MessageType: "question"}
	body := "danger; $(rm -rf /) `echo pwned` \"quoted\"\nsecond line"
	subject := "$(whoami) 'single'"
	id, err := cli.Send(context.Background(), "c915bfa1-c423-4deb-96f3-3552d45f0222", subject, body)
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if id != "msg_script" {
		t.Fatalf("messageId = %q", id)
	}
	stdin, err := os.ReadFile(filepath.Join(dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stdin) != body {
		t.Fatalf("stdin was altered:\n got: %q\nwant: %q", stdin, body)
	}
	argsRaw, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(argsRaw), "\n"), "\n")
	if !containsSeq(args, []string{"--subject", subject}) {
		t.Fatalf("subject was not passed as one literal argument: %q", args)
	}
}

func TestExecRunnerReportsNonZeroExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture is POSIX")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-orca")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho nope >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	res, err := ExecRunner{}.Run(context.Background(), script, nil, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.ExitCode != 3 {
		t.Fatalf("exit code = %d", res.ExitCode)
	}
	if !strings.Contains(string(res.Stderr), "nope") {
		t.Fatalf("stderr = %q", res.Stderr)
	}
}

func containsSeq(haystack, needle []string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		match := true
		for j := range needle {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// --- timeouts -------------------------------------------------------------
//
// A binary that never answers is the failure this adapter must survive: the
// Orca desktop app (Orca.exe) opens a GUI and does not exit, so every call has
// to be bounded and the error has to say what happened.

func TestEveryCallIsBoundedByDefault(t *testing.T) {
	cli := New("orca")
	if cli.Timeout != DefaultTimeout {
		t.Fatalf("Timeout = %s, want %s", cli.Timeout, DefaultTimeout)
	}
	if DefaultTimeout != 20*time.Second {
		t.Fatalf("DefaultTimeout = %s, want 20s", DefaultTimeout)
	}
	if cli.SendTimeout != DefaultSendTimeout || cli.VersionTimeout != DefaultVersionTimeout {
		t.Fatalf("send/version timeouts = %s/%s", cli.SendTimeout, cli.VersionTimeout)
	}
	if DefaultVersionTimeout > 5*time.Second {
		t.Fatalf("the --version probe must be short, got %s", DefaultVersionTimeout)
	}
}

func TestSilentCLIFailsWithTheFixedMessage(t *testing.T) {
	runner := &fakeRunner{onRun: func(ctx context.Context, _ call) (Result, error) {
		<-ctx.Done() // never answers, like a GUI that stays open
		return Result{}, ctx.Err()
	}}
	cli := newTestCLI(runner)
	cli.Timeout = 30 * time.Millisecond

	started := time.Now()
	_, err := cli.BotList(context.Background())
	elapsed := time.Since(started)

	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout in the chain: %v", err)
	}
	var timeoutErr *TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("expected *TimeoutError, got %T", err)
	}
	if got := err.Error(); got != "orca CLI did not answer within 30ms" {
		t.Fatalf("message = %q", got)
	}
	if timeoutErr.Timeout != 30*time.Millisecond {
		t.Fatalf("TimeoutError.Timeout = %s", timeoutErr.Timeout)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("BotList must return when the timeout fires, took %s", elapsed)
	}
}

func TestVersionProbeTimeoutIsDetectable(t *testing.T) {
	runner := &fakeRunner{onRun: func(ctx context.Context, _ call) (Result, error) {
		<-ctx.Done()
		return Result{}, ctx.Err()
	}}
	cli := newTestCLI(runner)
	cli.VersionTimeout = 20 * time.Millisecond

	_, err := cli.Version(context.Background())
	var timeoutErr *TimeoutError
	if !errors.As(err, &timeoutErr) {
		t.Fatalf("a silent --version must be a TimeoutError, got %v", err)
	}
	if timeoutErr.Timeout != 20*time.Millisecond {
		t.Fatalf("the probe must use VersionTimeout, got %s", timeoutErr.Timeout)
	}
}

func TestTheProcessIsKilledWhenTheTimeoutFires(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses /bin/sleep")
	}
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep is not available")
	}
	cli := New("sleep")
	started := time.Now()
	// A real process that ignores everything and sleeps: the context deadline
	// must kill it, not wait for it.
	_, err := cli.run(context.Background(), 200*time.Millisecond, []string{"30"}, nil)
	elapsed := time.Since(started)
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("expected ErrTimeout, got %v", err)
	}
	if elapsed > 10*time.Second {
		t.Fatalf("the child was not killed in time: %s", elapsed)
	}
}

// --- bot host (`--on <server>`) -------------------------------------------
//
// A bot may live on another Orca server (`--on orca.sbx`). Without it the CLI
// refuses the send: there is no resolution by bot id across servers.

const hostTestBot = "c915bfa1-c423-4deb-96f3-3552d45f0222"

func hostTestCLI(runner Runner, log *[]string) *OrcaCliAdapter {
	cli := newTestCLI(runner)
	cli.Log = func(format string, args ...any) {
		if log != nil {
			*log = append(*log, fmt.Sprintf(format, args...))
		}
	}
	return cli
}

func argsContain(args []string, want ...string) bool {
	for i := 0; i+len(want) <= len(args); i++ {
		match := true
		for j, w := range want {
			if args[i+j] != w {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func sendCalls(runner *fakeRunner) []call {
	var sends []call
	for _, c := range runner.calls {
		if len(c.args) > 0 && c.args[0] == "orchestration" {
			sends = append(sends, c)
		}
	}
	return sends
}

func refusal(message string) Result {
	return Result{ExitCode: 1, Stdout: jsonResult(fmt.Sprintf(`{"ok":false,"error":{"code":"runtime_error","message":%q}}`, message)).Stdout}
}

func TestSendArgsIncludeTheConfiguredServer(t *testing.T) {
	cli := New("orca")
	cli.OrcaOn = "orca.sbx"
	args, err := cli.SendArgs(SendRequest{BotUUID: hostTestBot, Body: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if !argsContain(args, "--on", "orca.sbx") {
		t.Fatalf("argv = %v", args)
	}
	// Without --on the argv stays as it was.
	cli.OrcaOn = ""
	args, _ = cli.SendArgs(SendRequest{BotUUID: hostTestBot, Body: "b"})
	if argsContain(args, "--on") {
		t.Fatalf("argv must not carry --on when none is configured: %v", args)
	}
}

func TestHostComesFromBotListWhenItSays(t *testing.T) {
	cases := []struct {
		name     string
		server   string
		selector string
	}{
		{"legacy string", `"orca.sbx"`, "orca.sbx"},
		{"official object", `{"name":"orca.sbx","on":"environment-123"}`, "environment-123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := &fakeRunner{onRun: func(_ context.Context, c call) (Result, error) {
				if len(c.args) > 0 && c.args[0] == "bot" {
					return jsonResult(`{"ok":true,"result":{"bots":[{"id":"c915bfa1-c423-4deb-96f3-3552d45f0222","name":"Developer","server":` + tc.server + `}]}}`), nil
				}
				return jsonResult(`{"ok":true,"result":{"messageId":"msg_1"}}`), nil
			}}
			var logs []string
			cli := hostTestCLI(runner, &logs)

			if _, err := cli.Send(context.Background(), hostTestBot, "s", "b"); err != nil {
				t.Fatalf("Send: %v", err)
			}
			sends := sendCalls(runner)
			if len(sends) != 1 || !argsContain(sends[0].args, "--on", tc.selector) {
				t.Fatalf("sends = %+v", sends)
			}
			if !strings.Contains(strings.Join(logs, "\n"), "orca host: "+tc.selector+" (from bot list)") {
				t.Fatalf("logs = %v", logs)
			}
			// The answer is cached: the second send does not read the bot list again.
			before := len(runner.calls)
			if _, err := cli.Send(context.Background(), hostTestBot, "s", "b2"); err != nil {
				t.Fatalf("second Send: %v", err)
			}
			if got := len(runner.calls) - before; got != 1 {
				t.Fatalf("the host lookup must be cached, %d extra calls", got)
			}
		})
	}
}

func TestSendRefusesBotWithoutUniqueServerSelector(t *testing.T) {
	cases := map[string]string{
		"object with display name only":   `{"id":"` + hostTestBot + `","name":"Developer","server":{"name":"shared"},"host":"fallback"}`,
		"object with non-string selector": `{"id":"` + hostTestBot + `","name":"Developer","server":{"name":"shared","on":123}}`,
		"same UUID across servers": `{"id":"` + hostTestBot + `","name":"Developer","server":"first"},
			{"id":"` + hostTestBot + `","name":"Developer","server":{"name":"second","on":"second-id"}}`,
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			runner := &fakeRunner{onRun: func(_ context.Context, _ call) (Result, error) {
				return jsonResult(`{"ok":true,"result":{"bots":[` + rows + `]}}`), nil
			}}
			cli := hostTestCLI(runner, nil)
			bots, err := cli.BotList(context.Background())
			if err != nil || len(bots) == 0 {
				t.Fatalf("BotList: %v, %v", bots, err)
			}
			_, err = cli.Send(context.Background(), hostTestBot, "s", "b")
			var failure *SendError
			if !errors.As(err, &failure) || failure.Outcome != OutcomeRefused || failure.Code != "invalid_bot_server" {
				t.Fatalf("expected invalid_bot_server refusal, got %v", err)
			}
			if sends := sendCalls(runner); len(sends) != 0 {
				t.Fatalf("ambiguous route invoked send: %+v", sends)
			}
		})
	}
}

func TestHostComesFromTheErrorAndRetriesOnce(t *testing.T) {
	var sends int
	runner := &fakeRunner{onRun: func(_ context.Context, c call) (Result, error) {
		if len(c.args) > 0 && c.args[0] == "bot" {
			// The real bot list carries no per-bot server.
			return jsonResult(`{"ok":true,"result":{"bots":[{"id":"c915bfa1-c423-4deb-96f3-3552d45f0222","name":"Developer"}],"clients":[{"name":"DESKTOP-PJNFA6R","bots":[]}]}}`), nil
		}
		sends++
		if argsContain(c.args, "--on", "orca.sbx") {
			return jsonResult(`{"ok":true,"result":{"messageId":"msg_retry"}}`), nil
		}
		return refusal("There is no bot named c915bfa1-… on this computer. Developer is on orca.sbx: use --on orca.sbx --to bot:Developer."), nil
	}}
	var logs []string
	cli := hostTestCLI(runner, &logs)

	id, err := cli.Send(context.Background(), hostTestBot, "s", "b")
	if err != nil {
		t.Fatalf("Send after the hinted retry: %v", err)
	}
	if id != "msg_retry" {
		t.Fatalf("messageId = %q", id)
	}
	if sends != 2 {
		t.Fatalf("expected the failed send plus one retry, got %d", sends)
	}
	sendsList := sendCalls(runner)
	if !argsContain(sendsList[1].args, "--on", "orca.sbx") {
		t.Fatalf("the retry must carry --on orca.sbx: %v", sendsList[1].args)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "orca host: orca.sbx (from retry)") {
		t.Fatalf("logs = %v", logs)
	}
}

func TestHostRetryHappensOnlyOnce(t *testing.T) {
	var sends int
	runner := &fakeRunner{onRun: func(_ context.Context, c call) (Result, error) {
		if len(c.args) > 0 && c.args[0] == "bot" {
			return jsonResult(`{"ok":true,"result":{"bots":[]}}`), nil
		}
		sends++
		return refusal("use --on orca.sbx --to bot:Developer"), nil
	}}
	cli := hostTestCLI(runner, nil)

	_, err := cli.Send(context.Background(), hostTestBot, "s", "b")
	if err == nil {
		t.Fatal("a second refusal must be reported")
	}
	var sendErr *SendError
	if !errors.As(err, &sendErr) || sendErr.Outcome != OutcomeRefused {
		t.Fatalf("err = %v", err)
	}
	if sends != 2 {
		t.Fatalf("exactly one retry is allowed, got %d sends", sends)
	}
}

func TestNoHostHintMeansNoRetry(t *testing.T) {
	var sends int
	runner := &fakeRunner{onRun: func(_ context.Context, c call) (Result, error) {
		if len(c.args) > 0 && c.args[0] == "bot" {
			return jsonResult(`{"ok":true,"result":{"bots":[]}}`), nil
		}
		sends++
		return refusal("bot is paused and rejected the message"), nil
	}}
	cli := hostTestCLI(runner, nil)
	if _, err := cli.Send(context.Background(), hostTestBot, "s", "b"); err == nil {
		t.Fatal("expected the refusal")
	}
	if sends != 1 {
		t.Fatalf("an error without a host hint must not retry, got %d", sends)
	}
}
