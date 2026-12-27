package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/approval"
	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/decisions"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device"
	"github.com/takezoh/agent-relay/daemon/internal/host"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// configFlags are the settings shared by run and doctor.
type configFlags struct {
	values config.Flags
}

func (cf *configFlags) add(fs *flag.FlagSet) {
	fs.StringVar(&cf.values.URL, "url", "", "router WebSocket URL (env "+config.EnvURL+")")
	fs.StringVar(&cf.values.DeviceName, "device-name", "", "label shown in the relay (env "+config.EnvDeviceName+")")
	fs.StringVar(&cf.values.HostName, "host-name", "", "stable name of this computer, part of its device id; lower-cased (env "+config.EnvHostName+", default the OS host name)")
	fs.StringVar(&cf.values.TokenFile, "token-file", "", "JSON Service Token file, mode 0600 (env "+config.EnvTokenFile+")")
	fs.StringVar(&cf.values.StateDir, "state-dir", "", "state directory (env "+config.EnvStateDir+")")
	fs.StringVar(&cf.values.OrcaBin, "orca", "", "Orca CLI executable (env "+config.EnvOrcaBin+")")
	fs.StringVar(&cf.values.OrcaOn, "orca-on", "", "Orca server that owns the target bots, passed as --on (env "+config.EnvOrcaOn+"; empty = discover from bot list or the send error)")
	fs.StringVar(&cf.values.OrcaFrom, "orca-from", "", "Orca sender handle passed as --from (env "+config.EnvOrcaFrom+")")
	fs.StringVar(&cf.values.MCPAddr, "mcp-addr", "", "loopback address for the local MCP server (env "+config.EnvMCPAddr+")")
	fs.StringVar(&cf.values.ToolName, "tool-name", "", "fixed MCP server name registered with bots (env "+config.EnvToolName+")")
	fs.StringVar(&cf.values.SendType, "send-type", "", "orca orchestration send --type (env "+config.EnvSendType+", default "+config.DefaultSendType+")")
	fs.StringVar(&cf.values.OrcaTargets, "orca-targets", "", "JSON file naming the Orca executors (local and sbx chains); empty = this computer only (env "+config.EnvOrcaTargets+")")
	fs.StringVar(&cf.values.AgentAuthOrigin, "agent-auth-origin", "", "Agent Auth origin for decide; set with --agent-auth-approver (env "+config.EnvAgentAuthOrigin+")")
	fs.StringVar(&cf.values.AgentAuthApprover, "agent-auth-approver", "", "the owner's Access subject who approves decide (env "+config.EnvAgentAuthApprover+")")
	fs.StringVar(&cf.values.BriefingCaller, "briefing-caller", "", "exact Agent address allowed to call answer (env "+config.EnvBriefingCaller+"); empty disables answer")
	fs.DurationVar(&cf.values.Heartbeat, "heartbeat", 0, "WebSocket ping interval (default 30s)")
	fs.DurationVar(&cf.values.SnapshotTTL, "snapshot-ttl", 0, "how long a bot list snapshot is reused (default 5m)")
	fs.DurationVar(&cf.values.SendTimeout, "send-timeout", 0, "timeout for one orca CLI send (default 120s)")
	fs.DurationVar(&cf.values.OrcaTimeout, "orca-timeout", 0, "timeout for one orca CLI call that is not a send (default 20s)")
	fs.DurationVar(&cf.values.ReconnectBase, "reconnect-base", 0, "first reconnect delay (default 1s)")
	fs.DurationVar(&cf.values.ReconnectMax, "reconnect-max", 0, "largest reconnect delay (default 60s)")
}

func (cf *configFlags) load() (config.Config, error) {
	return config.Load(cf.values, os.Getenv)
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[relayd] "+format+"\n", args...)
}

func runCommand(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	cf := &configFlags{}
	cf.add(fs)
	sanitizeOrcaEnv := fs.Bool("sanitize-orca-env", false, "drop inherited Orca session variables from CLI calls")
	dryRun := fs.Bool("dry-run", false, "log the Orca send instead of running it (nothing is handed over, so nothing is acknowledged)")
	handoffAgent := fs.String("handoff-agent-id", "", "stable Orca Bot ID allowed to see handoff tools in Local MCP")
	registerTools := fs.Bool("register-tools", true, "register the local MCP tool with every bot; only bots registered this way are declared (false declares every bot and leaves the tool URLs to you)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := cf.load()
	if err != nil {
		return err
	}
	// Configuration errors are fatal on purpose: `run` retries connection
	// failures forever (it is a resident process), so it must not start in a
	// state where every handshake fails.
	if !cfg.Token.Present() {
		return errors.New("no Service Token configured: set " + config.EnvTokenFile +
			" or " + config.EnvClientID + "/" + config.EnvClientSecret + " (this is a configuration error, so run exits instead of retrying)")
	}
	if _, err := cfg.EnsureStateDir(); err != nil {
		return err
	}

	cli := orca.New(cfg.OrcaBin)
	cli.OrcaOn = cfg.OrcaOn
	configureCLI(cli, cfg, *sanitizeOrcaEnv)

	// Without a targets file the daemon drives this computer's Orca. With one,
	// each bot is sent through the executor whose Orca holds it directly.
	var port device.OrcaPort = cli
	var items device.ItemsPort = cli
	ensureOne := func(ctx context.Context, bot orca.Bot, urlFor func(host string) string) error {
		return cli.EnsureTool(ctx, bot.Name, urlFor(localmcp.LoopbackHost))
	}
	if cfg.OrcaTargetsPath != "" {
		specs, err := config.LoadTargets(cfg.OrcaTargetsPath)
		if err != nil {
			return err
		}
		if cfg.OrcaOn != "" {
			logf("warning: %s is ignored when executors are configured (bots are sent through the executor that holds them)", config.EnvOrcaOn)
		}
		fl, err := buildFleet(specs, cfg.OrcaBin, func(c *orca.OrcaCliAdapter) { configureCLI(c, cfg, *sanitizeOrcaEnv) })
		if err != nil {
			return err
		}
		port = fl
		items = fl
		ensureOne = fl.EnsureTool
		logf("executors: %d configured (%s)", len(specs), executorNames(specs))
	}

	tokens, err := localmcp.OpenTokens(cfg.AgentTokensPath)
	if err != nil {
		return err
	}
	mcpServer, err := localmcp.New(localmcp.Options{
		RouterURL:      cfg.WorkerURL,
		StateDir:       cfg.StateDir,
		Addr:           cfg.MCPAddr,
		HandoffAgentID: strings.TrimSpace(*handoffAgent),
		Tokens:         tokens,
		ServerName:     normalizedToolName(cfg.ToolName),
		Version:        Version,
		Log:            logf,
	})
	if err != nil {
		return err
	}
	if err := mcpServer.Listen(); err != nil {
		return err
	}
	defer mcpServer.Close()

	ctx, stop := signalContext()
	defer stop()
	go func() {
		if err := mcpServer.Serve(ctx); err != nil && ctx.Err() == nil {
			logf("local MCP server stopped: %v", err)
		}
	}()

	// Registration is the daemon's responsibility, and a bot is declared only
	// once it can answer through the tool (it runs at hello and agents_refresh).
	registrar := newToolRegistrar(ensureOne, mcpServer.URLFor, tokens, cfg.ToolName, *registerTools && !*dryRun, logf)

	var delivery device.DeliveryPort = device.OrcaDelivery{Orca: port}
	if *dryRun {
		delivery = dryRunDelivery{cli: cli}
	}

	resolver := agents.New(port.BotList, cfg.SnapshotTTL)
	decide, err := newDecide(cfg, *dryRun, resolver, items, port)
	if err != nil {
		return err
	}
	if decide != nil {
		decide.Start(ctx)
		logf("decide: on (Agent Auth %s)", redactURL(cfg.AgentAuthOrigin))
	}
	if decide != nil && cfg.BriefingCaller != "" {
		logf("answer: on")
	} else {
		logf("answer: off")
	}

	orcaDevice, err := device.New(device.Options{
		Resolver:       resolver,
		Declare:        registrar.Declare,
		Delivery:       delivery,
		Items:          items,
		Decisions:      decide,
		BriefingCaller: cfg.BriefingCaller,
		DeviceName:     cfg.DeviceName,
		Platform:       runtime.GOOS + "/" + runtime.GOARCH,
		DaemonVersion:  Version,
		Log:            logf,
	})
	if err != nil {
		return err
	}

	logf("connecting as host %q (the relay keys this daemon by it)", cfg.HostName)
	return host.Run(ctx, host.Options{
		URL:       cfg.WorkerURL,
		Headers:   dialHeaders(cfg),
		Heartbeat: cfg.Heartbeat,
		BaseDelay: cfg.ReconnectBase,
		MaxDelay:  cfg.ReconnectMax,
		Log:       logf,
		Transport: host.DialTransport{Dial: transport.DefaultDialer},
		Device:    orcaDevice,
		OnCaller: func(caller *host.Caller) {
			mcpServer.SetCaller(func(ctx context.Context, agentID, op string, args json.RawMessage) (json.RawMessage, error) {
				return caller.Call(ctx, agentID, op, args)
			})
		},
	})
}

// dryRunDelivery logs the Orca call it would make and reports that nothing was
// sent, so the pass stops and no message is acknowledged.
type dryRunDelivery struct {
	cli *orca.OrcaCliAdapter
}

func (d dryRunDelivery) Deliver(_ context.Context, in device.Delivery) (device.Receipt, error) {
	args, err := d.cli.SendArgs(orca.SendRequest{BotUUID: in.BotID, Subject: in.Subject, Body: in.Body, IdempotencyKey: in.IdempotencyKey})
	if err != nil {
		return device.Receipt{}, err
	}
	logf("[dry-run] orca %s", strings.Join(args, " "))
	return device.Receipt{}, errors.New("dry-run: nothing was sent")
}

// dialHeaders is what the WebSocket handshake carries: the Service Token, and the
// host name, so that daemons sharing one token stay separate devices.
func dialHeaders(cfg config.Config) http.Header {
	headers := http.Header{}
	for name, value := range cfg.Token.Headers() {
		headers.Set(name, value)
	}
	if cfg.HostName != "" {
		headers.Set(config.HostHeader, cfg.HostName)
	}
	return headers
}

// executorNames lists the executor names for the start-up log line.
func executorNames(specs []config.Target) string {
	names := make([]string, 0, len(specs))
	for _, s := range specs {
		names = append(names, s.Name)
	}
	return strings.Join(names, ", ")
}

// normalizedToolName is the MCP namespace a bot sees (Orca turns '-' into '_').
func normalizedToolName(name string) string {
	if strings.TrimSpace(name) == "" {
		name = localmcp.DefaultServerName
	}
	return strings.ReplaceAll(name, "-", "_")
}

// wallClock is the production clock.
type wallClock struct{}

// Now implements host.Clock.
func (wallClock) Now() time.Time { return time.Now() }

// redactURL keeps the scheme and host (useful) and drops path/query (may carry
// a token in a hand-written URL).
func redactURL(raw string) string {
	if i := strings.Index(raw, "://"); i >= 0 {
		rest := raw[i+3:]
		if j := strings.IndexAny(rest, "/?#"); j >= 0 {
			return raw[:i+3] + rest[:j]
		}
	}
	return raw
}

// newDecide builds decide when Agent Auth is configured: nil otherwise, and in
// dry-run, where nothing may be sent. The daemon calls Agent Auth with its own
// Service Token, so the only new values are the origin and the approver.
func newDecide(cfg config.Config, dryRun bool, resolver *agents.Resolver, items device.ItemsPort, port device.OrcaPort) (*decisions.Service, error) {
	if !cfg.DecideEnabled() {
		return nil, nil
	}
	if dryRun {
		logf("decide: off in dry-run (nothing may be sent)")
		return nil, nil
	}
	headers := http.Header{}
	for name, value := range cfg.Token.Headers() {
		headers.Set(name, value)
	}
	return decisions.New(decisions.Options{
		Path: filepath.Join(cfg.StateDir, decisions.FileName),
		Auth: &approval.Client{Origin: cfg.AgentAuthOrigin, Headers: headers},
		Orca: struct {
			device.ItemsPort
			device.OrcaPort
		}{items, port},
		Resolve:  func(ctx context.Context, botID string) (orca.Bot, error) { return resolveBot(ctx, resolver, botID) },
		Approver: cfg.AgentAuthApprover,
		Log:      logf,
	})
}

// resolveBot finds a bot by id in Orca's current bot list.
func resolveBot(ctx context.Context, resolver *agents.Resolver, botID string) (orca.Bot, error) {
	snap, err := resolver.Snapshot(ctx)
	if err != nil {
		return orca.Bot{}, err
	}
	for _, bot := range snap.Bots {
		if strings.EqualFold(bot.ID, botID) {
			return bot, nil
		}
	}
	return orca.Bot{}, fmt.Errorf("bot %s is not in Orca's bot list", botID)
}
