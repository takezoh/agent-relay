package orca

import (
	"context"
	"errors"
	"reflect"
	"strings"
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
	if bin != "sbx" || !reflect.DeepEqual(args, []string{"exec", "-i", "--no-progress", "orca-vm", "orca", "bot", "list", "--json"}) {
		t.Fatalf("sbx wrap = %s %q", bin, args)
	}
}

func TestSSHHopQuotesEveryWord(t *testing.T) {
	subject := "it's a; rm -rf / $(id)"
	bin, args := SSHHop{Host: "dev@linux-host"}.Wrap("orca", []string{"orchestration", "send", "--subject", subject})
	if bin != "ssh" {
		t.Fatalf("bin = %q", bin)
	}
	if !reflect.DeepEqual(args[:4], []string{"-T", "-o", "BatchMode=yes", "dev@linux-host"}) {
		t.Fatalf("ssh options = %q", args[:4])
	}
	want := `'orca' 'orchestration' 'send' '--subject' 'it'\''s a; rm -rf / $(id)'`
	if args[4] != want {
		t.Fatalf("remote command\n got: %s\nwant: %s", args[4], want)
	}
}

// A chain runs the innermost hop first, so ssh wraps the sbx command as one
// remote string: ssh host 'sbx' 'exec' '-i' '--no-progress' 'VM' 'orca' ...
func TestHopChainNestsSbxInsideSSH(t *testing.T) {
	exec := &recExec{}
	runner := HopRunner{Hops: []Hop{SSHHop{Host: "linux-host"}, SbxHop{VM: "orca-vm"}}, Exec: exec}
	if _, err := runner.Run(context.Background(), "orca", []string{"bot", "list", "--json"}, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if exec.bin != "ssh" {
		t.Fatalf("outermost command = %q, want ssh", exec.bin)
	}
	want := `'sbx' 'exec' '-i' '--no-progress' 'orca-vm' 'orca' 'bot' 'list' '--json'`
	if exec.args[len(exec.args)-1] != want {
		t.Fatalf("remote command = %q, want %q", exec.args[len(exec.args)-1], want)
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
}

// OpenSSH exits 255 before the remote side answers. The call sent nothing, so it
// is a transport error (a refusal), not an outcome to leave unknown.
func TestSSHTransportFailureIsATransportError(t *testing.T) {
	exec := &recExec{result: Result{ExitCode: 255, Stderr: []byte("ssh: connect to host linux-host port 22: Connection refused\n")}}
	runner := HopRunner{Hops: []Hop{SSHHop{Host: "linux-host"}}, Exec: exec}
	_, err := runner.Run(context.Background(), "orca", []string{"--version"}, nil)
	var transport *TransportError
	if !errors.As(err, &transport) || transport.Hop != "ssh" || !strings.Contains(transport.Error(), "Connection refused") {
		t.Fatalf("want a TransportError carrying ssh's message, got %v", err)
	}
}

// A 255 that comes with Orca's own JSON is the remote command's answer.
func TestSSH255WithOrcaJSONIsNotTransport(t *testing.T) {
	exec := &recExec{result: Result{ExitCode: 255, Stdout: []byte(`{"ok":false}`)}}
	runner := HopRunner{Hops: []Hop{SSHHop{Host: "linux-host"}}, Exec: exec}
	if _, err := runner.Run(context.Background(), "orca", []string{"x"}, nil); err != nil {
		t.Fatalf("remote answer must pass through: %v", err)
	}
}

// A failed ssh transport leaves a send refused and retryable, not unknown.
func TestSendOverFailedSSHIsRefusedNotUnknown(t *testing.T) {
	exec := &recExec{result: Result{ExitCode: 255, Stderr: []byte("Permission denied\n")}}
	cli := New("orca")
	cli.Runner = HopRunner{Hops: []Hop{SSHHop{Host: "linux-host"}}, Exec: exec}
	cli.DirectOnly = true
	_, err := cli.SendDetailed(context.Background(), SendRequest{
		BotUUID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Subject: "s", Body: "b",
	})
	if OutcomeOf(err) != OutcomeRefused {
		t.Fatalf("outcome = %v, want refused (nothing was sent)", OutcomeOf(err))
	}
}

func TestShellJoinLeavesNoSpecialMeaning(t *testing.T) {
	got := ShellJoin([]string{"a b", "$HOME", "x'y", ""})
	want := `'a b' '$HOME' 'x'\''y' ''`
	if got != want {
		t.Fatalf("ShellJoin = %s, want %s", got, want)
	}
}
