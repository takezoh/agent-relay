package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/fleet"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
)

// sandboxHost is the name a sandbox VM uses for the computer that runs it. The
// sbx proxy forwards it to the host's localhost, so the Local MCP server stays on
// 127.0.0.1 (see README "Executors").
const sandboxHost = "host.docker.internal"

// configureCLI copies the daemon's CLI settings onto one adapter. The executor
// (Runner) and the bin are set by the caller.
func configureCLI(cli *orca.OrcaCliAdapter, cfg config.Config, sanitize bool) {
	cli.Log = logf
	cli.Timeout = cfg.OrcaTimeout
	cli.SendTimeout = cfg.SendTimeout
	cli.From = cfg.OrcaFrom
	cli.SanitizeEnvironment = sanitize
	cli.SelfBotID = cfg.SelfBotID
	cli.ToolName = cfg.ToolName
	cli.MessageType = cfg.SendType
}

// buildFleet gives every executor its own adapter, whose Runner carries the
// executor's hops. tune sets the settings every adapter shares.
func buildFleet(specs []config.Target, localBin string, tune func(*orca.OrcaCliAdapter)) (*fleet.Fleet, error) {

	targets := make([]fleet.Target, 0, len(specs))
	for _, spec := range specs {
		targets = append(targets, fleet.Target{
			Name:     spec.Name,
			Cli:      newExecutorCLI(spec, localBin, tune),
			ToolHost: toolHostOf(spec.Hops),
			// The VM's relayd, when the targets file names it: its bots get the
			// stdio relay command, which Orca accepts where the URL is refused.
			ToolRelayd: spec.Relayd,
		})
	}
	return fleet.New(targets, logf)
}

// toolHostOf is the host a bot in this executor uses to reach the Local MCP
// server. A bot inside a sandbox VM reaches the computer through sandboxHost; a
// bot on this computer uses loopback.
func toolHostOf(hops []config.Hop) string {
	for _, h := range hops {
		if h.Kind == "sbx" {
			return sandboxHost
		}
	}
	return localmcp.LoopbackHost
}

// newExecutorCLI is the adapter for one executor. Its bot list and sends never
// use `--on`: the executor's own Orca holds the bots (DirectOnly).
func newExecutorCLI(spec config.Target, localBin string, tune func(*orca.OrcaCliAdapter)) *orca.OrcaCliAdapter {
	bin := strings.TrimSpace(spec.Orca)
	if bin == "" {
		bin = "orca"
		if len(spec.Hops) == 0 {
			bin = localBin
		}
	}
	cli := orca.New(bin)
	cli.Runner = orca.HopRunner{Hops: hopsOf(spec.Hops)}
	cli.DirectOnly = true
	if tune != nil {
		tune(cli)
	}
	return cli
}

// hopsOf turns the validated hop settings into the adapter's hops, outermost first.
func hopsOf(specs []config.Hop) []orca.Hop {
	hops := make([]orca.Hop, 0, len(specs))
	for _, h := range specs {
		if h.Kind == "sbx" {
			hops = append(hops, orca.SbxHop{VM: h.VM})
		}
	}
	return hops
}

// doctorExecutors checks each executor with one bot list, through its hops.
// First it looks for the program the executor starts on this computer, so a
// missing one is reported as such and not as a failed bot list.
func doctorExecutors(ctx context.Context, specs []config.Target, localBin string, cfg config.Config,
	lookPath func(string) (string, error), record func(name string, ok bool, detail string)) {

	for _, spec := range specs {
		name := "executor " + spec.Name
		program := executorProgram(spec, localBin)
		if _, err := lookPath(program); err != nil {
			record(name, false, missingProgram(spec, program, err))
			continue
		}
		cli := newExecutorCLI(spec, localBin, func(c *orca.OrcaCliAdapter) { configureCLI(c, cfg, false) })
		bots, err := cli.BotList(ctx)
		if err != nil {
			record(name, false, fmt.Sprintf("bot list: %v", err))
			continue
		}
		record(name, true, fmt.Sprintf("%d bots listed directly (%s)", len(bots), describeHops(spec.Hops)))
	}
}

// executorProgram is the program an executor starts on this computer: sbx for a
// chain through a sandbox VM, the Orca CLI itself for the local executor.
func executorProgram(spec config.Target, localBin string) string {
	if len(spec.Hops) > 0 {
		return "sbx"
	}
	if bin := strings.TrimSpace(spec.Orca); bin != "" {
		return bin
	}
	if bin := strings.TrimSpace(localBin); bin != "" {
		return bin
	}
	return "orca"
}

// hasLocalExecutor reports whether an executor runs this computer's Orca CLI.
func hasLocalExecutor(specs []config.Target) bool {
	for _, spec := range specs {
		if len(spec.Hops) == 0 {
			return true
		}
	}
	return false
}

// missingProgram says what to do when an executor's program is not on this
// computer. For the local executor that usually means Orca runs only inside
// sandbox VMs here, so the local target does not belong in the file.
func missingProgram(spec config.Target, program string, err error) string {
	if len(spec.Hops) > 0 {
		return fmt.Sprintf("%s is not on this computer (%v); this executor runs Orca through %s", program, err, describeHops(spec.Hops))
	}
	return fmt.Sprintf("%q is not on this computer (%v). If Orca runs only inside sandbox VMs here, remove the %q executor from the targets file; otherwise point --orca (%s) at the Orca CLI",
		program, err, spec.Name, config.EnvOrcaBin)
}

// describeHops renders a chain for diagnostics, without any secret in it.
func describeHops(hops []config.Hop) string {
	if len(hops) == 0 {
		return "this computer"
	}
	parts := make([]string, 0, len(hops))
	for _, h := range hops {
		parts = append(parts, "sbx "+h.VM)
	}
	return strings.Join(parts, " -> ")
}
