package orca

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// botListWith answers `bot list` with one canned result.
func botListWith(res Result) *fakeRunner {
	return &fakeRunner{result: res}
}

func TestBotListRuntimeUnavailableIsNoBotsNotAFault(t *testing.T) {
	// The owner's measurement on the Linux host: exit 1, JSON error on stdout, nothing on stderr.
	runner := botListWith(Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"runtime_unavailable","message":"Orca is not running: no app socket"}}`),
		ExitCode: 1,
	})
	_, err := newTestCLI(runner).BotList(context.Background())
	if !errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatalf("err = %v, want ErrRuntimeUnavailable", err)
	}
	for _, want := range []string{"exited 1", "(runtime_unavailable)", "Orca is not running: no app socket"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q lacks %q", err.Error(), want)
		}
	}
}

func TestBotListStderrOnlyFailureKeepsTheExitCodeAndTheReason(t *testing.T) {
	// The VM's sbx exec without the CLI on its PATH: exit 127, the reason on stderr.
	runner := botListWith(Result{
		Stderr:   []byte("executable file `orca` not found in $PATH\n"),
		ExitCode: 127,
	})
	_, err := newTestCLI(runner).BotList(context.Background())
	var failure *CLIError
	if !errors.As(err, &failure) {
		t.Fatalf("err = %v, want *CLIError", err)
	}
	if failure.ExitCode != 127 || failure.Message != "executable file `orca` not found in $PATH" || failure.Code != "" {
		t.Fatalf("failure = %+v", failure)
	}
	if errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatal("a missing binary is a fault, not runtime_unavailable")
	}
}

func TestBotListOtherJSONErrorCodeIsReportedAsItIs(t *testing.T) {
	runner := botListWith(Result{
		Stdout:   []byte(`{"ok":false,"error":{"code":"internal","message":"bot store locked"}}`),
		ExitCode: 3,
	})
	_, err := newTestCLI(runner).BotList(context.Background())
	if errors.Is(err, ErrRuntimeUnavailable) {
		t.Fatal("code internal must not count as runtime_unavailable")
	}
	if got := err.Error(); got != "orca bot list exited 3 (internal): bot store locked" {
		t.Fatalf("error = %q", got)
	}
}

func TestBotListNonJSONStdoutIsTheMessageWhenStderrIsEmpty(t *testing.T) {
	runner := botListWith(Result{Stdout: []byte("Orca: usage error\nmore\n"), ExitCode: 2})
	_, err := newTestCLI(runner).BotList(context.Background())
	if got := err.Error(); got != "orca bot list exited 2: Orca: usage error" {
		t.Fatalf("error = %q", got)
	}
}

func TestBotListSilentFailureSaysSo(t *testing.T) {
	_, err := newTestCLI(botListWith(Result{ExitCode: 1})).BotList(context.Background())
	if got := err.Error(); got != "orca bot list exited 1: no output" {
		t.Fatalf("error = %q", got)
	}
}
