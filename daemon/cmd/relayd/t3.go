package main

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/devices/t3"
	"github.com/takezoh/agent-relay/daemon/internal/host"
	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// t3HostSuffix keeps the T3 device apart from the Orca device of the same
// computer: both use the same Service Token, and the host name is what makes
// their device ids differ.
const t3HostSuffix = "-t3"

// t3Command runs the T3 device: its own connection to the router, its own
// device id, and the T3 tools reached through the VM's relayd (--vm) or this
// computer's T3 (no --vm).
func t3Command(args []string) error {
	fs := flag.NewFlagSet("t3", flag.ContinueOnError)
	var flags config.Flags
	fs.StringVar(&flags.URL, "url", "", "router WebSocket URL (env "+config.EnvURL+")")
	fs.StringVar(&flags.TokenFile, "token-file", "", "JSON Service Token file, mode 0600 (env "+config.EnvTokenFile+")")
	fs.DurationVar(&flags.Heartbeat, "heartbeat", 0, "WebSocket ping interval (default 30s)")
	fs.DurationVar(&flags.ReconnectBase, "reconnect-base", 0, "first reconnect delay (default 1s)")
	fs.DurationVar(&flags.ReconnectMax, "reconnect-max", 0, "largest reconnect delay (default 60s)")
	hostName := fs.String("host-name", "", "stable name of this device, part of its device id (default the OS host name with "+t3HostSuffix+")")
	deviceName := fs.String("device-name", "T3", "label shown in the relay")
	vm := fs.String("vm", "", "sbx VM that runs T3; empty = T3 on this computer")
	vmRelayd := fs.String("vm-relayd", "", "relayd's absolute path inside the VM (required with --vm)")
	t3Bin := fs.String("t3", "t3", "t3 CLI, for T3 on this computer")
	stateDir := fs.String("state-dir", "", "where the T3 session is kept, for T3 on this computer (env "+config.EnvStateDir+")")
	if err := fs.Parse(args); err != nil {
		return err
	}
	flags.StateDir = *stateDir
	cfg, err := config.Load(flags, func(name string) string {
		// The host name and the device label are this device's own; the
		// Orca device's variables would make the two devices one.
		if name == config.EnvHostName || name == config.EnvDeviceName {
			return ""
		}
		return os.Getenv(name)
	})
	if err != nil {
		return err
	}
	cfg.HostName = strings.ToLower(strings.TrimSpace(*hostName))
	if cfg.HostName == "" {
		osHost, _ := os.Hostname()
		cfg.HostName = strings.ToLower(strings.TrimSpace(osHost)) + t3HostSuffix
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if !cfg.Token.Present() {
		return errors.New("no Service Token configured: set " + config.EnvTokenFile +
			" or " + config.EnvClientID + "/" + config.EnvClientSecret)
	}

	var port t3.Port
	if *vm != "" {
		if !strings.HasPrefix(*vmRelayd, "/") {
			return errors.New("--vm-relayd must be relayd's absolute path inside the VM")
		}
		port = t3.Hop{VM: *vm, Relayd: *vmRelayd}
		logf("T3 is reached through sbx VM %s", *vm)
	} else {
		port, err = localT3(*t3Bin, cfg.StateDir)
		if err != nil {
			return err
		}
	}
	device, err := t3.New(t3.Options{
		Port:          port,
		DeviceName:    *deviceName,
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		DaemonVersion: Version,
		Log:           logf,
	})
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	logf("connecting as host %q (the relay keys this device by it)", cfg.HostName)
	return host.Run(ctx, host.Options{
		URL:       cfg.WorkerURL,
		Headers:   dialHeaders(cfg),
		Heartbeat: cfg.Heartbeat,
		BaseDelay: cfg.ReconnectBase,
		MaxDelay:  cfg.ReconnectMax,
		Log:       logf,
		Transport: host.DialTransport{Dial: transport.DefaultDialer},
		Device:    device,
	})
}

// t3CallCommand answers one T3 request on stdin, for the T3 device on the
// host (`sbx exec -i <VM> relayd t3-call`). It holds the T3 session in the
// state directory and prints only the answer.
func t3CallCommand(args []string) error {
	fs := flag.NewFlagSet("t3-call", flag.ContinueOnError)
	t3Bin := fs.String("t3", "t3", "t3 CLI")
	stateDir := fs.String("state-dir", "", "where the T3 session is kept (default relayd's state directory)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir := strings.TrimSpace(*stateDir)
	if dir == "" {
		dir = firstNonEmptyEnv(config.EnvStateDir, config.DefaultStateDir())
	}
	port, err := localT3(*t3Bin, dir)
	if err != nil {
		return err
	}
	ctx, stop := signalContext()
	defer stop()
	return t3.Serve(ctx, port, os.Stdin, os.Stdout)
}

// localT3 is the T3 server on this computer, with its session kept in stateDir.
func localT3(bin, stateDir string) (*t3.Direct, error) {
	home := t3.DefaultHome()
	origin, err := t3.ResolveOrigin(home)
	if err != nil {
		return nil, err
	}
	return &t3.Direct{
		Origin: origin,
		Sessions: &t3.Sessions{
			Path:  filepath.Join(stateDir, t3.SessionFileName),
			Issue: t3.CLIIssuer(bin, home),
		},
	}, nil
}

func firstNonEmptyEnv(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}
