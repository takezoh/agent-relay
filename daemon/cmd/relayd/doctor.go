package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
)

type check struct {
	name   string
	ok     bool
	detail string
}

// doctorBudget bounds the CLI checks as a group (three checks, each with its own
// bound): `doctor` reports a broken CLI instead of waiting for it.
const doctorBudget = 30 * time.Second

func (c check) String() string {
	status := "FAIL"
	if c.ok {
		status = "ok"
	}
	return fmt.Sprintf("%s\t%s\t%s", status, c.name, c.detail)
}

// doctorCommand checks configuration and CLI connectivity without sending
// anything to any bot.
func doctorCommand(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cf := &configFlags{}
	cf.add(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}

	var checks []check
	record := func(name string, ok bool, detail string) {
		checks = append(checks, check{name: name, ok: ok, detail: detail})
	}

	cfg, cfgErr := cf.load()
	if cfgErr != nil {
		record("configuration", false, cfgErr.Error())
	} else {
		record("configuration", true, fmt.Sprintf("worker %s, device %q, host %q, state %s, send type %q", redactURL(cfg.WorkerURL), cfg.DeviceName, cfg.HostName, cfg.StateDir, cfg.SendType))
	}

	if cfgErr == nil {
		if _, err := cfg.EnsureStateDir(); err != nil {
			record("state directory", false, err.Error())
		} else if probe, err := os.CreateTemp(cfg.StateDir, ".doctor-*"); err != nil {
			record("state directory", false, err.Error())
		} else {
			probe.Close()
			os.Remove(probe.Name())
			record("state directory", true, cfg.StateDir+" is writable")
		}

		switch {
		case cfg.Token.Present():
			record("service token", true, "loaded from "+cfg.TokenSource+" (value not shown)")
		case cfg.TokenSource != "":
			record("service token", false, "incomplete pair from "+cfg.TokenSource)
		default:
			record("service token", false, "set "+config.EnvClientID+"/"+config.EnvClientSecret+" or "+config.EnvTokenFile)
		}

		if info, err := os.Stat(cfg.MCPTokenPath); err == nil {
			if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
				record("loopback token file", false, fmt.Sprintf("%s is mode %04o; chmod 600 it", cfg.MCPTokenPath, info.Mode().Perm()))
			} else {
				record("loopback token file", true, fmt.Sprintf("%s exists (mode %04o)", cfg.MCPTokenPath, info.Mode().Perm()))
			}
		} else {
			record("loopback token file", true, cfg.MCPTokenPath+" (written on run)")
		}

		if ln, err := net.Listen("tcp", cfg.MCPAddr); err != nil {
			record("local MCP address", false, fmt.Sprintf("%s is not bindable: %v", cfg.MCPAddr, err))
		} else {
			ln.Close()
			record("local MCP address", true, cfg.MCPAddr+" is bindable")
		}

		store, err := dispatch.NewFileStore(filepath.Join(cfg.StateDir, "outbox.json"), dispatch.DefaultStoreLimit)
		if err != nil {
			record("outbox", false, err.Error())
		} else {
			record("outbox", true, fmt.Sprintf("%d records in %s", store.Len(), store.Path()))
		}
	}

	bin := "orca"
	orcaTimeout := orca.DefaultTimeout
	if cfgErr == nil {
		if cfg.OrcaBin != "" {
			bin = cfg.OrcaBin
		}
		orcaTimeout = cfg.OrcaTimeout
	}

	// Every CLI check is bounded, and so is the whole group: `doctor` must
	// always return. A binary that never answers (the Orca desktop app opens a
	// GUI and does not exit) used to hang this command forever.
	base, stop := signalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(base, doctorBudget)
	defer cancel()

	if path, err := exec.LookPath(bin); err != nil {
		record("orca CLI", false, fmt.Sprintf("%q is not executable: %v", bin, err))
	} else {
		cli := orca.New(path)
		cli.Timeout = orcaTimeout
		// The `--version` probe is also the CLI-vs-GUI test: it uses a short
		// bound (orca.DefaultVersionTimeout).
		if version, err := cli.Version(ctx); err != nil {
			var timeoutErr *orca.TimeoutError
			if errors.As(err, &timeoutErr) {
				record("orca CLI", false, fmt.Sprintf(
					"%s did not answer --version within %s: this is not the Orca CLI. The desktop Orca.exe opens a GUI and never returns; point %s at the `orca` command (the CLI).",
					path, orca.DefaultVersionTimeout, config.EnvOrcaBin))
			} else {
				record("orca CLI", false, fmt.Sprintf("%s: %v", path, err))
			}
			record("bot list", false, "skipped: the orca CLI did not answer --version")
		} else {
			record("orca CLI", true, fmt.Sprintf("%s (%s)", path, truncate(version, 80)))
			if bots, err := cli.BotList(ctx); err != nil {
				var timeoutErr *orca.TimeoutError
				if errors.As(err, &timeoutErr) {
					record("bot list", false, fmt.Sprintf("%v; %s is not answering like the CLI (desktop app?) or the CLI is wedged", err, path))
				} else {
					record("bot list", false, err.Error())
				}
			} else {
				record("bot list", true, fmt.Sprintf("%d bots", len(bots)))
			}
		}
	}

	if cfgErr == nil && cfg.OrcaTargetsPath != "" {
		if specs, err := config.LoadTargets(cfg.OrcaTargetsPath); err != nil {
			record("executors file", false, err.Error())
		} else {
			doctorExecutors(ctx, specs, cfg.OrcaBin, cfg, record)
		}
	}

	if cfgErr == nil {
		record("tool registration", true,
			fmt.Sprintf("run registers it on start-up (--register-tools, on by default): orca bot tools add http://%s/t/<token>/mcp --name %s --bot <name>", cfg.MCPAddr, cfg.ToolName))
	}

	failed := 0
	fmt.Println("CHECK\tNAME\tDETAIL")
	for _, c := range checks {
		fmt.Println(c.String())
		if !c.ok {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d check(s) failed", failed)
	}
	return nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
