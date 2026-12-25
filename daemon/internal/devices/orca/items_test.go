package orca

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadArgv(t *testing.T) {
	bot := Bot{ID: "00000000-0000-4000-8000-000000000001", Name: "Example Bot", Host: "orca.sbx"}
	cases := []struct {
		name string
		run  func(*OrcaCliAdapter) error
		want []string
	}{
		{
			name: "list with environment and statuses",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.ItemList(context.Background(), bot, []string{"needs_you", "in_progress"}, 25)
				return err
			},
			want: []string{
				"bot", "item", "list", "--bot", "Example Bot",
				"--environment", "orca.sbx", "--status", "needs-you,in-progress",
				"--limit", "25", "--json",
			},
		},
		{
			name: "list without environment or statuses",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.ItemList(context.Background(), Bot{Name: "Example Bot"}, nil, 50)
				return err
			},
			want: []string{
				"bot", "item", "list", "--bot", "Example Bot", "--limit", "50", "--json",
			},
		},
		{
			name: "show with after and environment",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.ItemShow(context.Background(), bot, 12, "e6176")
				return err
			},
			want: []string{
				"bot", "item", "show", "12", "--after", "e6176",
				"--environment", "orca.sbx", "--json",
			},
		},
		{
			name: "show without after or environment",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.ItemShow(context.Background(), Bot{Name: "Example Bot"}, 12, "")
				return err
			},
			want: []string{"bot", "item", "show", "12", "--json"},
		},
		{
			name: "worker show with environment",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.WorkerShow(context.Background(), bot, "ctx_0000000000a1")
				return err
			},
			want: []string{
				"orchestration", "worker-show", "--dispatch", "ctx_0000000000a1",
				"--environment", "orca.sbx", "--json", "--full",
			},
		},
		{
			name: "worker show without environment",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.WorkerShow(context.Background(), Bot{Name: "Example Bot"}, "ctx_0000000000a1")
				return err
			},
			want: []string{
				"orchestration", "worker-show", "--dispatch", "ctx_0000000000a1", "--json", "--full",
			},
		},
	}
	result := jsonResult(`{"ok":true,"result":{"items":[],"nextCursor":null,"item":{},"events":[],"state":"ready"}}`)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runner := &fakeRunner{result: result}
			cli := newTestCLI(runner)
			if err := c.run(cli); err != nil {
				t.Fatalf("read: %v", err)
			}
			if len(runner.calls) != 1 {
				t.Fatalf("calls = %d, want 1", len(runner.calls))
			}
			got := runner.calls[0].args
			if strings.Join(got, "\x00") != strings.Join(c.want, "\x00") {
				t.Fatalf("argv mismatch\n got: %q\nwant: %q", got, c.want)
			}
		})
	}
}

// DirectOnly never passes --environment even when the bot carries a host.
func TestReadArgvDirectOnlyOmitsEnvironment(t *testing.T) {
	bot := Bot{ID: "00000000-0000-4000-8000-000000000001", Name: "Example Bot", Host: "orca.sbx"}
	runner := &fakeRunner{result: jsonResult(`{"ok":true,"result":{"items":[],"nextCursor":null}}`)}
	cli := newTestCLI(runner)
	cli.DirectOnly = true
	if _, err := cli.ItemList(context.Background(), bot, []string{"needs_you"}, 10); err != nil {
		t.Fatalf("ItemList: %v", err)
	}
	for _, arg := range runner.calls[0].args {
		if arg == "--environment" {
			t.Fatalf("DirectOnly passed --environment: %q", runner.calls[0].args)
		}
	}
}

// ok:false with exit 0 is a *CLIError, like a non-zero exit.
func TestReadRefusalWithExitZeroIsACLIError(t *testing.T) {
	refusal := jsonResult(`{"ok":false,"error":{"code":"invalid_argument","message":"No bot named X"}}`)
	bot := Bot{ID: "00000000-0000-4000-8000-000000000001", Name: "X"}
	cases := []struct {
		name string
		run  func(*OrcaCliAdapter) error
	}{
		{"list", func(cli *OrcaCliAdapter) error {
			_, err := cli.ItemList(context.Background(), bot, nil, 50)
			return err
		}},
		{"show", func(cli *OrcaCliAdapter) error {
			_, err := cli.ItemShow(context.Background(), bot, 1, "")
			return err
		}},
		{"worker", func(cli *OrcaCliAdapter) error {
			_, err := cli.WorkerShow(context.Background(), bot, "ctx_1")
			return err
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cli := newTestCLI(&fakeRunner{result: refusal})
			err := c.run(cli)
			if err == nil {
				t.Fatal("expected an error for ok:false")
			}
			var cliErr *CLIError
			if !errors.As(err, &cliErr) {
				t.Fatalf("error %T = %v, want *CLIError", err, err)
			}
			if cliErr.ExitCode != 0 || cliErr.Code != "invalid_argument" || cliErr.Message != "No bot named X" {
				t.Fatalf("CLIError = %+v", cliErr)
			}
		})
	}
}

// ParseWorker reads the full record Orca prints: testdata holds a real
// `worker-show --json --full` answer of a Claude chat worker at a permission
// prompt, with its identifiers replaced. A chat worker's record has no
// observation.agentWait at all: Orca's wait probe never ran for it.
func TestParseWorkerReadsTheFullRecord(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "worker-show-full-blocked.json"))
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := ParseEnvelope(raw)
	if err != nil || !envelope.OK {
		t.Fatalf("envelope = %+v, %v", envelope, err)
	}
	worker, err := ParseWorker(envelope.Result)
	if err != nil {
		t.Fatal(err)
	}
	want := Worker{DispatchID: "ctx_0000000000a1", State: "ready", Stage: "input_accepted", Liveness: "live", AgentState: "blocked"}
	if worker != want {
		t.Fatalf("worker = %+v, want %+v", worker, want)
	}
}

// agentWait: absent (never looked), null (looked, no wait) and a value.
func TestParseWorkerAgentWait(t *testing.T) {
	cases := []struct {
		name        string
		observation string
		want        AgentWait
	}{
		{"absent", `{"status":"live"}`, AgentWait{}},
		{"null", `{"status":"live","agentWait":null}`, AgentWait{Looked: true}},
		{"value", `{"status":"live","agentWait":{"reason":"Allow Bash?","source":"hook"}}`,
			AgentWait{Looked: true, Waiting: true, Reason: "Allow Bash?", Source: "hook"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			raw := `{"worker":{"dispatchId":"ctx_1","state":"ready"},"projection":{"liveness":{"verdict":"live"},"stage":{"activity":"working"}},"observation":` + c.observation + `}`
			worker, err := ParseWorker([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if worker.Wait != c.want || worker.AgentState != "working" || worker.DispatchID != "ctx_1" {
				t.Fatalf("worker = %+v, want wait %+v", worker, c.want)
			}
		})
	}
	if _, err := ParseWorker([]byte(`{"observation":{"agentWait":"yes"}}`)); err == nil {
		t.Fatal("an agentWait that is not an object must be an error")
	}
}

// A bot on this computer whose worker runs on a paired server: this computer
// keeps only Orca's summary (no projection, the server's name, as read on
// 2026-12-25), and the worker is read again there.
func TestWorkerShowReadsASummarizedWorkerOnItsServer(t *testing.T) {
	summary := `{"ok":true,"result":{"dispatch":{"id":"ctx_0000000000a1","status":"dispatched"},"worker":{"dispatchId":"ctx_0000000000a1","state":"ready","stage":"server_record"},"projection":null,"observation":{"status":"unverifiable","exactWorker":false},"server":{"name":"orca.sbx","reachable":true}}}`
	full := `{"ok":true,"result":{"dispatch":{"id":"ctx_0000000000a1"},"worker":{"dispatchId":"ctx_0000000000a1","state":"ready","stage":"input_accepted"},"projection":{"liveness":{"verdict":"live"},"stage":{"activity":"blocked"}},"observation":{"status":"live"}}}`
	local := Bot{ID: "00000000-0000-4000-8000-000000000001", Name: "Example Bot"}
	cases := []struct {
		name   string
		bot    Bot
		direct bool
		remote string
		want   Worker
		calls  int
	}{
		{"read there", local, false, full, Worker{DispatchID: "ctx_0000000000a1", State: "ready", Stage: "input_accepted", Liveness: "live", AgentState: "blocked"}, 2},
		{"there unreadable: the summary", local, false, `{"ok":false,"error":{"code":"unreachable","message":"down"}}`, Worker{DispatchID: "ctx_0000000000a1", State: "ready", Stage: "server_record", Server: "orca.sbx"}, 2},
		// Production runs every executor DirectOnly (--orca-targets): the first
		// read names no server, and the worker is still read on its own.
		{"executor mode reads it there too", local, true, full, Worker{DispatchID: "ctx_0000000000a1", State: "ready", Stage: "input_accepted", Liveness: "live", AgentState: "blocked"}, 2},
		{"executor mode, there unreadable: the summary", local, true, `{"ok":false,"error":{"code":"unreachable","message":"down"}}`, Worker{DispatchID: "ctx_0000000000a1", State: "ready", Stage: "server_record", Server: "orca.sbx"}, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runner := &fakeRunner{onRun: func(_ context.Context, call call) (Result, error) {
				if strings.Contains(strings.Join(call.args, " "), "--environment orca.sbx") {
					return jsonResult(c.remote), nil
				}
				return jsonResult(summary), nil
			}}
			cli := newTestCLI(runner)
			cli.DirectOnly = c.direct
			worker, err := cli.WorkerShow(context.Background(), c.bot, "ctx_0000000000a1")
			if err != nil || worker != c.want || len(runner.calls) != c.calls {
				t.Fatalf("worker = %+v, %v after %d calls; want %+v after %d", worker, err, len(runner.calls), c.want, c.calls)
			}
			if c.calls == 2 {
				want := []string{"orchestration", "worker-show", "--dispatch", "ctx_0000000000a1", "--environment", "orca.sbx", "--json", "--full"}
				if strings.Join(runner.calls[1].args, "\x00") != strings.Join(want, "\x00") {
					t.Fatalf("second read = %q", runner.calls[1].args)
				}
			}
		})
	}
}

// Nothing that could read as a flag goes to the CLI: a dispatch id, or a
// server name taken from Orca's own record.
func TestWorkerShowRefusesValuesThatAreNotIDs(t *testing.T) {
	runner := &fakeRunner{result: jsonResult(`{"ok":true,"result":{"worker":{"state":"ready"},"projection":null,"server":{"name":"--pairing-code=x"}}}`)}
	cli := newTestCLI(runner)
	if _, err := cli.WorkerShow(context.Background(), Bot{Name: "Example Bot"}, "--environment=x"); err == nil || len(runner.calls) != 0 {
		t.Fatalf("a flag-like dispatch: err=%v after %d calls", err, len(runner.calls))
	}
	worker, err := cli.WorkerShow(context.Background(), Bot{Name: "Example Bot"}, "ctx_0000000000a1")
	if err != nil || len(runner.calls) != 1 || worker.Server != "--pairing-code=x" {
		t.Fatalf("a flag-like server name must not be read again: %+v, %v after %d calls", worker, err, len(runner.calls))
	}
}
