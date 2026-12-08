package orca

import (
	"bytes"
	"context"
	"fmt"
	"strings"
)

// Hop carries one Orca CLI invocation to the computer or VM where that Orca
// runs. A chain of hops is written outermost first: the first hop is the one
// this process starts, and each later hop runs inside it. Wrapping walks the
// chain from the innermost hop outwards.
//
// The three executors the daemon knows are:
//   - local: an empty chain. `orca` runs on this computer as it is.
//   - SbxHop: `sbx exec -i <VM> orca ...` inside a sandbox VM on this computer.
//   - SSHHop: `ssh <host> '<command>'` on another computer. Its command can be a
//     sbx exec, so `ssh host` + `sbx` reaches a VM on that computer.
type Hop interface {
	// Wrap returns the command that runs bin with args one level further out.
	Wrap(bin string, args []string) (string, []string)
}

// SbxHop runs the command inside a Docker sandbox VM: `sbx exec -i --no-progress
// <VM> <bin> <args...>`. -i keeps STDIN open, which `--body-file -` needs.
// --no-progress keeps sbx's progress lines out of the JSON answer. The argv is
// passed as separate words, so no shell is involved on this side.
type SbxHop struct {
	VM string
}

// Wrap implements Hop.
func (h SbxHop) Wrap(bin string, args []string) (string, []string) {
	out := append([]string{"exec", "-i", "--no-progress", h.VM, bin}, args...)
	return "sbx", out
}

// SSHHop runs the command on another computer over ssh. The remote side gets one
// command string, and every word of the inner command is single-quoted, so a
// subject or a bot id cannot become shell syntax. -T disables the pseudo-terminal
// and BatchMode stops ssh from asking for a password on the stdin that carries
// the message body.
type SSHHop struct {
	Host string
}

// Wrap implements Hop.
func (h SSHHop) Wrap(bin string, args []string) (string, []string) {
	remote := ShellJoin(append([]string{bin}, args...))
	return "ssh", []string{"-T", "-o", "BatchMode=yes", h.Host, remote}
}

// ShellJoin quotes each word for a POSIX shell and joins them with spaces. Every
// word is single-quoted, so no character in it is special.
func ShellJoin(words []string) string {
	quoted := make([]string, len(words))
	for i, w := range words {
		quoted[i] = "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

// sshTransportExit is the exit status OpenSSH uses for its own failures (it
// could not connect or authenticate). A remote command that ran reports its own
// status instead.
const sshTransportExit = 255

// TransportError is an ssh hop that failed before the remote Orca answered. Such
// a call sent nothing, so the adapter may report it as a refusal (retryable),
// not as an unknown outcome.
type TransportError struct {
	Hop    string
	Stderr string
}

func (e *TransportError) Error() string {
	return fmt.Sprintf("orca transport %s failed before Orca answered: %s", e.Hop, e.Stderr)
}

// HopRunner runs the CLI through a chain of hops. With no hops it is the local
// executor. It implements EnvRunner, so the adapter's environment rules still
// apply to the local process (ssh and sbx inherit it).
type HopRunner struct {
	Hops []Hop
	// Exec runs the outermost command on this computer. Nil means ExecRunner.
	Exec EnvRunner
}

// Run implements Runner with the inherited environment.
func (r HopRunner) Run(ctx context.Context, bin string, args []string, stdin []byte) (Result, error) {
	return r.RunEnv(ctx, bin, args, stdin, nil)
}

// RunEnv implements EnvRunner.
func (r HopRunner) RunEnv(ctx context.Context, bin string, args []string, stdin []byte, env []string) (Result, error) {
	for i := len(r.Hops) - 1; i >= 0; i-- {
		bin, args = r.Hops[i].Wrap(bin, args)
	}
	exec := r.Exec
	if exec == nil {
		exec = ExecRunner{}
	}
	res, err := exec.RunEnv(ctx, bin, args, stdin, env)
	if err != nil || len(r.Hops) == 0 {
		return res, err
	}
	if _, isSSH := r.Hops[0].(SSHHop); isSSH && res.ExitCode == sshTransportExit && len(bytes.TrimSpace(res.Stdout)) == 0 {
		return res, &TransportError{Hop: "ssh", Stderr: firstLine(res.Stderr)}
	}
	return res, nil
}
