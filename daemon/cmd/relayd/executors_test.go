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
