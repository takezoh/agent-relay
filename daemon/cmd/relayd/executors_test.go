package main

import (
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
