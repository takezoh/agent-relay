package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/fleet"
)

// configureCLI copies the daemon's CLI settings onto one adapter. The executor
// (Runner) and the bin are set by the caller.
func configureCLI(cli *orca.OrcaCliAdapter, cfg config.Config, sanitize bool) {
	cli.Log = logf
	cli.Timeout = cfg.OrcaTimeout
	cli.SendTimeout = cfg.SendTimeout
	cli.CheckPeriod = cfg.CheckTimeout
	cli.From = cfg.OrcaFrom
	cli.SanitizeEnvironment = sanitize
	cli.SelfBotID = cfg.SelfBotID
	cli.ToolName = cfg.ToolName
	cli.MessageType = cfg.SendType
}

// buildFleet gives every executor its own adapter, whose Runner carries the
// executor's hops. local is the adapter for this computer's mailbox. tune sets
// the settings every adapter shares.
func buildFleet(specs []config.Target, localBin string, tune func(*orca.OrcaCliAdapter),
	local *orca.OrcaCliAdapter) (*fleet.Fleet, error) {

	targets := make([]fleet.Target, 0, len(specs))
	for _, spec := range specs {
		targets = append(targets, fleet.Target{Name: spec.Name, Cli: newExecutorCLI(spec, localBin, tune)})
	}
	return fleet.New(targets, local, logf)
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
		switch h.Kind {
		case "ssh":
			hops = append(hops, orca.SSHHop{Host: h.Host})
		case "sbx":
			hops = append(hops, orca.SbxHop{VM: h.VM})
		}
	}
	return hops
}

// doctorExecutors checks each executor with one bot list, through its hops.
func doctorExecutors(ctx context.Context, specs []config.Target, localBin string, cfg config.Config,
	record func(name string, ok bool, detail string)) {

	for _, spec := range specs {
		cli := newExecutorCLI(spec, localBin, func(c *orca.OrcaCliAdapter) { configureCLI(c, cfg, false) })
		bots, err := cli.BotList(ctx)
		name := "executor " + spec.Name
		if err != nil {
			record(name, false, fmt.Sprintf("bot list: %v", err))
			continue
		}
		record(name, true, fmt.Sprintf("%d bots listed directly (%s)", len(bots), describeHops(spec.Hops)))
	}
}

// describeHops renders a chain for diagnostics, without any secret in it.
func describeHops(hops []config.Hop) string {
	if len(hops) == 0 {
		return "this computer"
	}
	parts := make([]string, 0, len(hops))
	for _, h := range hops {
		if h.Kind == "ssh" {
			parts = append(parts, "ssh "+h.Host)
		} else {
			parts = append(parts, "sbx "+h.VM)
		}
	}
	return strings.Join(parts, " -> ")
}
