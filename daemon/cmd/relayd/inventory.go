package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/config"
)

// inventoryCommand prints the bots Orca knows about, using the same adapter
// the daemon uses at dispatch time.
func inventoryCommand(args []string) error {
	fs := flag.NewFlagSet("inventory", flag.ContinueOnError)
	orcaBin := fs.String("orca", "", "Orca CLI executable (env "+"ORCA_BIN"+")")
	asJSON := fs.Bool("json", false, "print the raw snapshot as JSON")
	timeout := fs.Duration("timeout", 0, "CLI timeout (default "+orca.DefaultTimeout.String()+")")
	targetsPath := fs.String("targets", "", "targets file (env "+config.EnvOrcaTargets+"): list the bots of every executor and where each is sent from")
	if err := fs.Parse(args); err != nil {
		return err
	}
	bin := *orcaBin
	if bin == "" {
		bin = os.Getenv("ORCA_BIN")
	}
	cli := orca.New(bin)
	if *timeout > 0 {
		cli.Timeout = *timeout
	}

	ctx, stop := signalContext()
	defer stop()
	if *targetsPath == "" {
		*targetsPath = os.Getenv(config.EnvOrcaTargets)
	}
	if *targetsPath != "" {
		return inventoryExecutors(ctx, *targetsPath, bin, *timeout, *asJSON)
	}
	bots, err := cli.BotList(ctx)
	if err != nil {
		return err
	}
	sort.SliceStable(bots, func(i, j int) bool {
		return bots[i].Name < bots[j].Name
	})
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(bots)
	}
	if len(bots) == 0 {
		fmt.Println("no bots")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "BOT ID\tNAME\tPAUSED\tSPECIALTY")
	for _, bot := range bots {
		specialty := bot.Specialty
		if specialty == "" {
			specialty = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%t\t%s\n", bot.ID, bot.Name, bot.Paused, specialty)
	}
	return w.Flush()
}

// inventoryExecutors prints the bots of every executor, with the executor each is
// sent through, and the bots that cannot be sent to and why.
func inventoryExecutors(ctx context.Context, path, bin string, timeout time.Duration, asJSON bool) error {
	specs, err := config.LoadTargets(path)
	if err != nil {
		return err
	}
	tune := func(c *orca.OrcaCliAdapter) {
		if timeout > 0 {
			c.Timeout = timeout
		}
	}
	fl, err := buildFleet(specs, bin, tune, orca.New(bin))
	if err != nil {
		return err
	}
	table, err := fl.Refresh(ctx)
	if err != nil {
		return err
	}
	bots := table.Bots()
	sort.SliceStable(bots, func(i, j int) bool { return bots[i].Name < bots[j].Name })
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"bots": bots, "unreachable": table.Unreachable})
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "BOT ID\tNAME\tPAUSED\tSENT VIA")
	for _, bot := range bots {
		fmt.Fprintf(w, "%s\t%s\t%t\t%s\n", bot.ID, bot.Name, bot.Paused, table.Routes[strings.ToLower(bot.ID)].Target)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, u := range table.Unreachable {
		if u.BotID != "" {
			fmt.Printf("NOT SENDABLE\t%s (%s)\t%s\n", u.BotName, u.BotID, u.Reason)
		} else {
			fmt.Printf("EXECUTOR DOWN\t%s\t%s\n", u.Target, u.Reason)
		}
	}
	return nil
}
