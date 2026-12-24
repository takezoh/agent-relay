package orca

import (
	"context"
	"errors"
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
				"--environment", "orca.sbx", "--json",
			},
		},
		{
			name: "worker show without environment",
			run: func(cli *OrcaCliAdapter) error {
				_, err := cli.WorkerShow(context.Background(), Bot{Name: "Example Bot"}, "ctx_0000000000a1")
				return err
			},
			want: []string{
				"orchestration", "worker-show", "--dispatch", "ctx_0000000000a1", "--json",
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
