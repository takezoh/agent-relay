package fleet

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// answerer answers `bot list` with a fixed result and nothing else.
type answerer struct {
	result orca.Result
}

func (a answerer) Run(_ context.Context, _ string, _ []string, _ []byte) (orca.Result, error) {
	return a.result, nil
}

// logSink collects the lines the fleet logs, so a test can read them.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *logSink) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprintf(format, args...))
}

func (s *logSink) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.lines, "\n")
}

func adapterAnswering(res orca.Result) *orca.OrcaCliAdapter {
	c := orca.New("orca")
	c.Runner = answerer{result: res}
	c.Timeout = time.Second
	c.DirectOnly = true
	return c
}

// runtimeUnavailable is the owner's measured answer of a Linux host without a running Orca.
var runtimeUnavailable = orca.Result{
	Stdout:   []byte(`{"ok":false,"error":{"code":"runtime_unavailable","message":"Orca is not running: no app socket"}}`),
	ExitCode: 1,
}

// The local executor has no Orca running; the sbx executor lists a bot. The
// sbx bot is still published, and the local answer is information, not an error.
func TestRuntimeUnavailableExecutorHoldsNoBotsAndIsNotAnError(t *testing.T) {
	sbx := &fakeExecutor{name: "sbx", bots: botsJSON(bot(coachID, "Wellness Coach", ""))}
	sink := &logSink{}
	f, err := New([]Target{
		{Name: "local", Cli: adapterAnswering(runtimeUnavailable), ToolHost: "127.0.0.1"},
		{Name: "sbx", Cli: cli(sbx), ToolHost: "host.docker.internal"},
	}, sink.logf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	bots, err := f.BotList(context.Background())
	if err != nil {
		t.Fatalf("BotList with one executor answering: %v", err)
	}
	if len(bots) != 1 || bots[0].Name != "Wellness Coach" {
		t.Fatalf("bots = %+v, want the sbx bot only", bots)
	}
	table, _ := f.Table()
	if len(table.Unreachable) != 0 {
		t.Fatalf("unreachable = %+v, want none", table.Unreachable)
	}
	logs := sink.text()
	if !strings.Contains(logs, "info: executor local: no Orca is running there") {
		t.Fatalf("logs = %q, want an info line for local", logs)
	}
	if strings.Contains(logs, "error:") {
		t.Fatalf("logs = %q, runtime_unavailable must not be logged as an error", logs)
	}
}

// When every executor fails, the error names each one with its exit status and
// the CLI's own reason, so the log shows why no Bots were published.
func TestEveryExecutorFailingLogsItsExitCodeAndReason(t *testing.T) {
	sink := &logSink{}
	local := answerer{result: orca.Result{Stdout: []byte("Orca: usage error\n"), ExitCode: 2}}
	sbx := answerer{result: orca.Result{Stderr: []byte("executable file `orca` not found in $PATH\n"), ExitCode: 127}}
	lc := orca.New("orca")
	lc.Runner = local
	sc := orca.New("orca")
	sc.Runner = sbx
	f, err := New([]Target{
		{Name: "local", Cli: lc, ToolHost: "127.0.0.1"},
		{Name: "sbx", Cli: sc, ToolHost: "host.docker.internal"},
	}, sink.logf)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = f.Refresh(context.Background())
	if err == nil {
		t.Fatal("no executor answered: Refresh must return an error")
	}
	for _, want := range []string{"executor local", "exited 2", "Orca: usage error", "executor sbx", "exited 127", "executable file `orca` not found"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err.Error(), want)
		}
	}
	if logs := sink.text(); !strings.Contains(logs, "error: executor sbx: bot list failed: orca bot list exited 127") {
		t.Fatalf("logs = %q, want the sbx failure with its exit code", logs)
	}
}
