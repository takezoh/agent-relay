package orca

import (
	"context"
	"reflect"
	"testing"
)

// recExec is the local executor the hops wrap. It records the final command and
// answers with a canned result.
type recExec struct {
	bin    string
	args   []string
	stdin  string
	result Result
}

func (r *recExec) Run(ctx context.Context, bin string, args []string, stdin []byte) (Result, error) {
	return r.RunEnv(ctx, bin, args, stdin, nil)
}

func (r *recExec) RunEnv(_ context.Context, bin string, args []string, stdin []byte, _ []string) (Result, error) {
	r.bin, r.args, r.stdin = bin, append([]string(nil), args...), string(stdin)
	return r.result, nil
}

func TestSbxHopWrapsWithStdinOpen(t *testing.T) {
	bin, args := SbxHop{VM: "orca-vm"}.Wrap("orca", []string{"bot", "list", "--json"})
	if bin != "sbx" || !reflect.DeepEqual(args, []string{"exec", "-i", "orca-vm", "orca", "bot", "list", "--json"}) {
		t.Fatalf("sbx wrap = %s %q", bin, args)
	}
}

// sbx v0.54.1 rejects --no-progress (exit 125, "unknown flag"), so no hop passes it.
func TestSbxHopPassesNoFlagThatSbxRejects(t *testing.T) {
	_, args := SbxHop{VM: "orca"}.Wrap("/home/agent/.orca/cli/bin/orca", []string{"bot", "list", "--json"})
	for _, a := range args {
		if a == "--no-progress" {
			t.Fatalf("sbx exec must not get --no-progress: %q", args)
		}
	}
}

// The VM's PATH does not hold the CLI, so the absolute path the targets file
// gives is the word sbx runs, unchanged.
func TestSbxHopRunsTheAbsoluteCLIPathInsideTheVM(t *testing.T) {
	_, args := SbxHop{VM: "orca"}.Wrap("/home/agent/.orca/cli/bin/orca", []string{"bot", "list", "--json"})
	want := []string{"exec", "-i", "orca", "/home/agent/.orca/cli/bin/orca", "bot", "list", "--json"}
	if !reflect.DeepEqual(args, want) {
		t.Fatalf("args = %q, want %q", args, want)
	}
}

func TestHopRunnerLocalWithoutHopsRunsOrcaDirectly(t *testing.T) {
	exec := &recExec{}
	runner := HopRunner{Exec: exec}
	if _, err := runner.RunEnv(context.Background(), "/opt/orca", []string{"--version"}, []byte("in"), nil); err != nil {
		t.Fatalf("RunEnv: %v", err)
	}
	if exec.bin != "/opt/orca" || !reflect.DeepEqual(exec.args, []string{"--version"}) || exec.stdin != "in" {
		t.Fatalf("local run = %s %q stdin=%q", exec.bin, exec.args, exec.stdin)
	}
}

func TestHopRunnerStdinReachesTheSendThroughSbx(t *testing.T) {
	exec := &recExec{}
	runner := HopRunner{Hops: []Hop{SbxHop{VM: "orca-vm"}}, Exec: exec}
	if _, err := runner.Run(context.Background(), "orca", []string{"orchestration", "send", "--body-file", "-"}, []byte("hello")); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if exec.bin != "sbx" || exec.stdin != "hello" {
		t.Fatalf("sbx run = %s stdin=%q", exec.bin, exec.stdin)
	}
	want := []string{"exec", "-i", "orca-vm", "orca", "orchestration", "send", "--body-file", "-"}
	if !reflect.DeepEqual(exec.args, want) {
		t.Fatalf("sbx args = %q, want %q", exec.args, want)
	}
}
