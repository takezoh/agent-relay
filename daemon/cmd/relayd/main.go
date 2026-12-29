// Command relayd is the Local Daemon: it keeps one WebSocket open to the
// Worker, turns `dispatch` frames into `orca orchestration send` calls, and
// serves the loopback MCP tool bots use to answer.
//
// Subcommands:
//
//	run        Run continuously (WebSocket + Local MCP)
//	inventory  Show the inventory from `orca bot list --json`
//	doctor     Check configuration and Orca CLI connectivity
//	t3         Run the T3 device (its own WebSocket, T3's tools)
//
// Logs go to stderr; stdout stays free of diagnostics so a wrapper can parse
// machine-readable output.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// Version is the daemon version reported in `hello` and `doctor`.
const Version = "0.1.0"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "relayd:", err)
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		usage(os.Stderr)
		return errors.New("a subcommand is required")
	}
	switch args[0] {
	case "run":
		return runCommand(args[1:])
	case "inventory":
		return inventoryCommand(args[1:])
	case "doctor":
		return doctorCommand(args[1:])
	case "mcp-stdio":
		return mcpStdioCommand(args[1:])
	case "handoff-stdio":
		return handoffStdioCommand(args[1:])
	case "t3":
		return t3Command(args[1:])
	case "t3-call":
		return t3CallCommand(args[1:])
	case "version", "--version", "-version":
		fmt.Println(Version)
		return nil
	case "help", "--help", "-h":
		usage(os.Stdout)
		return nil
	default:
		usage(os.Stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func usage(w *os.File) {
	fmt.Fprint(w, `usage: relayd <command> [flags]

commands:
  run         connect to the Worker and serve the local MCP tool
  inventory   print the bots from "orca bot list --json"
  doctor      check configuration and Orca CLI connectivity
  mcp-stdio   relay a bot's stdio MCP to the local MCP server (registered by run)
  handoff-stdio  relay ToolSmith stdio to the dedicated Handoff MCP endpoint
  t3          connect the T3 device and relay its tools to the T3 server
  t3-call     answer one T3 request on stdin (run by t3 inside the VM)
  version     print the daemon version

run "relayd <command> -h" for the flags of a command.
`)
}

// signalContext cancels on SIGINT/SIGTERM.
func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}
