package orca

import (
	"context"
)

// Hop carries one Orca CLI invocation to the VM where that Orca runs. A chain of
// hops is written outermost first: the first hop is the one this process starts,
// and each later hop runs inside it. Wrapping walks the chain from the innermost
// hop outwards.
//
// The executors the daemon knows are:
//   - local: an empty chain. `orca` runs on this computer as it is.
//   - SbxHop: `sbx exec -i <VM> orca ...` inside a sandbox VM on this computer.
//
// Each computer runs its own relayd and connects to the Relay directly, so no
// hop crosses between computers.
type Hop interface {
	// Wrap returns the command that runs bin with args one level further out.
	Wrap(bin string, args []string) (string, []string)
}

// SbxHop runs the command inside a Docker sandbox VM: `sbx exec -i <VM> <bin>
// <args...>`. -i keeps STDIN open, which `--body-file -` needs. The argv is passed
// as separate words, so no shell is involved on this side.
//
// sbx v0.54.1 has no `--no-progress` flag (exec takes -e, --env, --env-file, -i,
// -t, -u and -w), so none is passed. The VM's PATH does not hold the Orca CLI
// either: bin must be the CLI's absolute path inside the VM (the targets file's
// "orca" field). The exec flags are the ones sbx v0.54.1 lists; see the
// operations notes before relying on them on another sbx version.
//
// --no-progress was meant to keep progress lines out of the JSON answer. Nothing
// replaces it: -t is not passed, so sbx gets no terminal, and the Orca reply is
// read from stdout from its first '{' to its last '}' (ParseEnvelope), so a line
// printed around the document does not break it. stderr is only quoted in errors.
type SbxHop struct {
	VM string
}

// Wrap implements Hop.
func (h SbxHop) Wrap(bin string, args []string) (string, []string) {
	out := append([]string{"exec", "-i", h.VM, bin}, args...)
	return "sbx", out
}

// HopRunner runs the CLI through a chain of hops. With no hops it is the local
// executor. It implements EnvRunner, so the adapter's environment rules still
// apply to the local process (sbx inherits it).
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
	return exec.RunEnv(ctx, bin, args, stdin, env)
}
