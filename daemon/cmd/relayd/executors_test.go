package main

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
)

// A bot in a sandbox VM reaches the computer through host.docker.internal; a bot
// on this computer uses loopback.
func TestToolHostOfFollowsTheChain(t *testing.T) {
	if got := toolHostOf(nil); got != localmcp.LoopbackHost {
		t.Fatalf("local executor host = %q", got)
	}
	if got := toolHostOf([]config.Hop{{Kind: "sbx", VM: "orca"}}); got != "host.docker.internal" {
		t.Fatalf("sbx executor host = %q", got)
	}
}

// The VM's PATH does not hold the Orca CLI, so the sbx executor runs the absolute
// path its targets entry names. An entry without a path falls back to `orca`.
func TestSbxExecutorRunsTheCLIPathItNames(t *testing.T) {
	const inVM = "/home/agent/.orca/cli/bin/orca"
	hops := []config.Hop{{Kind: "sbx", VM: "orca"}}

	withPath := newExecutorCLI(config.Target{Name: "sbx", Orca: inVM, Hops: hops}, "/usr/bin/orca-ide", nil)
	if withPath.Bin != inVM {
		t.Fatalf("sbx bin = %q, want %q", withPath.Bin, inVM)
	}
	withoutPath := newExecutorCLI(config.Target{Name: "sbx", Hops: hops}, "/usr/bin/orca-ide", nil)
	if withoutPath.Bin != "orca" {
		t.Fatalf("sbx bin without a path = %q, want orca", withoutPath.Bin)
	}
}

// This computer's executor runs the local ORCA_BIN, unless its entry names one.
func TestLocalExecutorRunsTheLocalBinary(t *testing.T) {
	local := newExecutorCLI(config.Target{Name: "local"}, "/usr/bin/orca-ide", nil)
	if local.Bin != "/usr/bin/orca-ide" {
		t.Fatalf("local bin = %q", local.Bin)
	}
}

// An executor starts sbx when its chain goes through a sandbox VM, and the Orca
// CLI itself when it is the local executor.
func TestExecutorProgramIsSbxForAChainAndTheOrcaCLIForLocal(t *testing.T) {
	sbx := config.Target{Name: "sbx", Hops: []config.Hop{{Kind: "sbx", VM: "orca"}}}
	if got := executorProgram(sbx, "/opt/orca"); got != "sbx" {
		t.Fatalf("sbx executor program = %q", got)
	}
	if got := executorProgram(config.Target{Name: "local"}, "/opt/orca"); got != "/opt/orca" {
		t.Fatalf("local executor program = %q", got)
	}
	if got := executorProgram(config.Target{Name: "local", Orca: "orca-beta"}, "/opt/orca"); got != "orca-beta" {
		t.Fatalf("a target's own orca wins: %q", got)
	}
	if hasLocalExecutor([]config.Target{sbx}) || !hasLocalExecutor([]config.Target{sbx, {Name: "local"}}) {
		t.Fatal("hasLocalExecutor must be true only when a target has no hops")
	}
}

// On a computer where Orca runs only inside sandbox VMs, a local executor can
// never list bots. doctor says that the program is missing and what to do,
// instead of a failed bot list, and runs nothing for it.
func TestDoctorReportsAMissingExecutorProgramAndTheFix(t *testing.T) {
	specs := []config.Target{
		{Name: "local"},
		{Name: "sbx", Hops: []config.Hop{{Kind: "sbx", VM: "orca"}}},
	}
	var looked []string
	missing := func(program string) (string, error) {
		looked = append(looked, program)
		return "", errors.New("executable file not found in $PATH")
	}
	got := map[string]string{}
	doctorExecutors(context.Background(), specs, "orca", config.Config{}, missing, func(name string, ok bool, detail string) {
		if ok {
			t.Fatalf("%s must fail: %s", name, detail)
		}
		got[name] = detail
	})
	if strings.Join(looked, ",") != "orca,sbx" {
		t.Fatalf("looked up %q", looked)
	}
	if !strings.Contains(got["executor local"], `remove the "local" executor from the targets file`) {
		t.Fatalf("local detail = %q", got["executor local"])
	}
	if !strings.Contains(got["executor sbx"], "sbx is not on this computer") || !strings.Contains(got["executor sbx"], "sbx orca") {
		t.Fatalf("sbx detail = %q", got["executor sbx"])
	}
}
