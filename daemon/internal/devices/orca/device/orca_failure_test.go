// The Orca CLI's failure modes, fixed with a fake (design 2.4 / step 2).
//
// Each test is one way the real CLI refused the daemon, replayed by
// daemon/internal/relay/fake.Orca against the real adapter. What is asserted is
// the recovery: the environment is sanitised, `--on` is learned and retried
// once, a timeout gives up — and nothing loops.

package device

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
)

const failureTestBot = fake.DeveloperBotID

// sessionEnv is an environment that carries an ORCA_* variable the adapter's
// list does not know: the "unlisted session variable" case, which only the
// whole-namespace retry can settle.
func sessionEnv() []string {
	return []string{"PATH=/usr/bin", "ORCA_UNLISTED_SESSION_TOKEN=abc"}
}

func TestConsumerFencedIsRetriedOnceWithTheOrcaNamespaceRemoved(t *testing.T) {
	o := fake.NewOrca("")
	o.FenceOnOrcaEnv = true

	cli := o.CLI()
	cli.SanitizeEnvironment = true
	cli.Environ = sessionEnv
	cli.From = "term_daemon"

	if _, err := cli.Send(context.Background(), failureTestBot, "s", "b"); err != nil {
		t.Fatalf("the retry with every ORCA_* removed must deliver: %v", err)
	}
	attempts := o.Attempts()
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2 (fenced + cleared retry): %+v", len(attempts), attempts)
	}
	// The first attempt is already sanitised of the known session variables...
	if got := envValue(attempts[0].Env, "ORCA_UNLISTED_SESSION_TOKEN"); got != "abc" {
		t.Fatalf("the first attempt must inherit the unknown ORCA_* variable, env = %v", attempts[0].Env)
	}
	// ...and the one retry removes the whole namespace.
	for _, entry := range attempts[1].Env {
		if strings.HasPrefix(strings.ToUpper(entry), "ORCA_") {
			t.Fatalf("the retry must carry no ORCA_* variable: %v", attempts[1].Env)
		}
	}
	if got := envValue(attempts[1].Env, "PATH"); got != "/usr/bin" {
		t.Fatalf("the rest of the environment must survive: %v", attempts[1].Env)
	}
	// The sender handle is on both attempts: the fence is about the session, not
	// about --from being missing.
	for i, attempt := range attempts {
		if attempt.From != "term_daemon" {
			t.Fatalf("attempt %d must pass --from: %+v", i, attempt)
		}
	}
}

func TestAKnownSessionVariableIsDroppedOnTheFirstAttempt(t *testing.T) {
	o := fake.NewOrca("")
	o.FenceOnOrcaEnv = true

	cli := o.CLI()
	cli.SanitizeEnvironment = true
	cli.Environ = func() []string {
		return []string{"PATH=/usr/bin", "ORCA_AGENT_SESSION_ID=orca_session_id:abc", "ORCA_TERMINAL_HANDLE=term_1"}
	}
	if _, err := cli.Send(context.Background(), failureTestBot, "s", "b"); err != nil {
		t.Fatalf("send: %v", err)
	}
	if attempts := o.Attempts(); len(attempts) != 1 {
		t.Fatalf("a sanitised first attempt must be enough, got %d attempts", len(attempts))
	}
	env := o.EnvOf()
	if v := envValue(env, "ORCA_AGENT_SESSION_ID"); v != "" {
		t.Fatalf("ORCA_AGENT_SESSION_ID reached the CLI: %v", env)
	}
	if v := envValue(env, "ORCA_TERMINAL_HANDLE"); v != "" {
		t.Fatalf("ORCA_TERMINAL_HANDLE reached the CLI: %v", env)
	}
}

func TestWithoutOptInSendPreservesSessionEvenOnFence(t *testing.T) {
	o := fake.NewOrca("")
	o.FenceOnOrcaEnv = true
	cli := o.CLI()
	cli.Environ = func() []string {
		return []string{"ORCA_AGENT_SESSION_ID=orca_session_id:abc"}
	}

	_, err := cli.Send(context.Background(), failureTestBot, "s", "b")
	if orca.ReasonOf(err) != orca.ReasonConsumerFenced {
		t.Fatalf("expected the original fence, got %v", err)
	}
	attempts := o.Attempts()
	if len(attempts) != 1 || envValue(attempts[0].Env, "ORCA_AGENT_SESSION_ID") != "orca_session_id:abc" {
		t.Fatalf("expected one attempt with inherited session, got %+v", attempts)
	}
}

func TestASecondFenceIsReportedNotRetried(t *testing.T) {
	o := fake.NewOrca("")
	o.FenceAlways = true

	cli := o.CLI()
	cli.SanitizeEnvironment = true
	cli.Environ = sessionEnv
	if _, err := cli.Send(context.Background(), failureTestBot, "s", "b"); err == nil {
		t.Fatal("expected the fence to be reported")
	} else if got := orca.ReasonOf(err); got != orca.ReasonConsumerFenced {
		t.Fatalf("reason = %q, want %q (%v)", got, orca.ReasonConsumerFenced, err)
	}
	if attempts := o.Attempts(); len(attempts) != 2 {
		t.Fatalf("exactly one cleared retry is allowed, got %d attempts", len(attempts))
	}
}

func TestNoActiveSenderTerminalNeedsTheHandleAndIsNotRetried(t *testing.T) {
	o := fake.NewOrca("")
	o.RequireFrom = true

	cli := o.CLI()
	cli.Environ = func() []string { return []string{"PATH=/usr/bin"} }
	_, err := cli.Send(context.Background(), failureTestBot, "s", "b")
	if err == nil {
		t.Fatal("expected no_active_sender_terminal")
	}
	if got := orca.ReasonOf(err); got != orca.ReasonNoActiveSenderTerminal {
		t.Fatalf("reason = %q (%v)", got, err)
	}
	var sendErr *orca.SendError
	if !errors.As(err, &sendErr) || string(sendErr.Reason) != sendErr.Code {
		t.Fatalf("the typed reason must be the code an operator sees: %+v", sendErr)
	}
	if attempts := o.Attempts(); len(attempts) != 1 {
		t.Fatalf("there is nothing to retry without a handle, got %d attempts", len(attempts))
	}

	// With a handle, the recovery is the argument itself: one attempt.
	cli.From = "term_daemon"
	if _, err := cli.Send(context.Background(), failureTestBot, "s", "b"); err != nil {
		t.Fatalf("a configured handle must deliver: %v", err)
	}
	attempts := o.Attempts()
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2 (one failed, one delivered)", len(attempts))
	}
	if attempts[1].From != "term_daemon" {
		t.Fatalf("the second attempt must carry --from: %+v", attempts[1])
	}
}

func TestOnRequiredIsLearnedAndRetriedOnce(t *testing.T) {
	o := fake.NewOrca("orca.sbx")
	cli := o.CLI()
	cli.Environ = func() []string { return []string{"PATH=/usr/bin"} }

	if _, err := cli.Send(context.Background(), failureTestBot, "s", "b"); err != nil {
		t.Fatalf("the hinted retry must deliver: %v", err)
	}
	attempts := o.Attempts()
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(attempts), attempts)
	}
	if attempts[0].On != "" || attempts[1].On != "orca.sbx" {
		t.Fatalf("attempts = %+v", attempts)
	}

	// The learned server is cached: a third send is one attempt with --on.
	if _, err := cli.Send(context.Background(), failureTestBot, "s", "b2"); err != nil {
		t.Fatalf("second send: %v", err)
	}
	attempts = o.Attempts()
	if len(attempts) != 3 {
		t.Fatalf("a cached host must not retry, got %d attempts: %+v", len(attempts), attempts)
	}
	if attempts[2].On != "orca.sbx" {
		t.Fatalf("the cached attempt must carry --on orca.sbx: %+v", attempts[2])
	}
}

func TestSendTimeoutGivesUpWithoutRetrying(t *testing.T) {
	o := fake.NewOrca("")
	o.BlockSend = true

	cli := o.CLI()
	cli.Environ = func() []string { return []string{"PATH=/usr/bin"} }
	cli.SendTimeout = 30 * time.Millisecond

	started := time.Now()
	_, err := cli.Send(context.Background(), failureTestBot, "s", "b")
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("the adapter waited %s for a silent CLI", elapsed)
	}
	if got := orca.ReasonOf(err); got != orca.ReasonTimeout {
		t.Fatalf("reason = %q, want timeout (%v)", got, err)
	}
	if got := orca.OutcomeOf(err); got != orca.OutcomeUnknown {
		t.Fatalf("a timeout may have delivered, so the outcome is unknown, got %v", got)
	}
	if attempts := o.Attempts(); len(attempts) != 1 {
		t.Fatalf("a timeout must not be retried, got %d attempts", len(attempts))
	}
}

// envValue reads one variable out of a []string environment ("" when absent).
func envValue(env []string, name string) string {
	for _, entry := range env {
		if key, value, ok := strings.Cut(entry, "="); ok && key == name {
			return value
		}
	}
	return ""
}
