package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"sort"
	"text/tabwriter"

	"github.com/takezoh/agent-relay/adapters/orca"
)

// inventoryCommand prints the bots Orca knows about, using the same adapter
// the daemon uses at dispatch time.
func inventoryCommand(args []string) error {
	fs := flag.NewFlagSet("inventory", flag.ContinueOnError)
	orcaBin := fs.String("orca", "", "Orca CLI executable (env "+"ORCA_BIN"+")")
	asJSON := fs.Bool("json", false, "print the raw snapshot as JSON")
	timeout := fs.Duration("timeout", 0, "CLI timeout (default "+orca.DefaultTimeout.String()+")")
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
