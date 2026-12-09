package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/config"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/relay"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
	"github.com/takezoh/agent-relay/daemon/internal/wss"
)

// configFlags are the settings shared by run and doctor.
type configFlags struct {
	values config.Flags
}

func (cf *configFlags) add(fs *flag.FlagSet) {
	fs.StringVar(&cf.values.URL, "url", "", "Worker WebSocket URL (env "+config.EnvURL+")")
	fs.StringVar(&cf.values.DeviceName, "device-name", "", "label shown in the Worker (env "+config.EnvDeviceName+")")
	fs.StringVar(&cf.values.HostName, "host-name", "", "stable name of this computer, part of its device id; lower-cased (env "+config.EnvHostName+", default the OS host name)")
	fs.StringVar(&cf.values.TokenFile, "token-file", "", "JSON Service Token file, mode 0600 (env "+config.EnvTokenFile+")")
	fs.StringVar(&cf.values.StateDir, "state-dir", "", "state directory (env "+config.EnvStateDir+")")
	fs.StringVar(&cf.values.OrcaBin, "orca", "", "Orca CLI executable (env "+config.EnvOrcaBin+")")
	fs.StringVar(&cf.values.OrcaOn, "orca-on", "", "Orca server that owns the target bots, passed as --on (env "+config.EnvOrcaOn+"; empty = discover from bot list or the send error)")
	fs.StringVar(&cf.values.SelfBotID, "self-bot-id", "", "this device's own bot UUID (env "+config.EnvSelfBotID+")")
	fs.StringVar(&cf.values.OrcaFrom, "orca-from", "", "Orca sender handle passed as --from (env "+config.EnvOrcaFrom+")")
	fs.StringVar(&cf.values.OrcaMailbox, "orca-mailbox", "", "terminal handle for fallback reply polling (env "+config.EnvOrcaMailbox+")")
	fs.StringVar(&cf.values.MCPAddr, "mcp-addr", "", "loopback address for the local MCP server (env "+config.EnvMCPAddr+")")
	fs.StringVar(&cf.values.ToolName, "tool-name", "", "fixed MCP server name registered with bots (env "+config.EnvToolName+")")
	fs.StringVar(&cf.values.SendType, "send-type", "", "orca orchestration send --type (env "+config.EnvSendType+", default "+config.DefaultSendType+")")
	fs.StringVar(&cf.values.OrcaTargets, "orca-targets", "", "JSON file naming the Orca executors (local and sbx chains); empty = this computer only (env "+config.EnvOrcaTargets+")")
	fs.DurationVar(&cf.values.Heartbeat, "heartbeat", 0, "WebSocket ping interval (default 30s)")
	fs.DurationVar(&cf.values.SnapshotTTL, "snapshot-ttl", 0, "how long a bot list snapshot is reused (default 5m)")
	fs.DurationVar(&cf.values.SendTimeout, "send-timeout", 0, "timeout for one orca CLI send (default 120s)")
	fs.DurationVar(&cf.values.OrcaTimeout, "orca-timeout", 0, "timeout for one orca CLI call that is not a send (default 20s)")
	fs.DurationVar(&cf.values.ReplyPoll, "reply-poll", 0, "mailbox polling interval (default 20s)")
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
	dryRun := fs.Bool("dry-run", false, "plan Orca calls without running them")
	registerTools := fs.Bool("register-tools", true, "register the local MCP tool with every bot (default on: it is how bots answer; --register-tools=false disables it)")
	outboxLimit := fs.Int("outbox-limit", dispatch.DefaultStoreLimit, "how many messages the local outbox keeps")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, err := cf.load()
	if err != nil {
		return err
	}
	// Configuration errors are fatal on purpose: a missing token would make
	// every handshake fail, and `run` retries failures forever (it is a
	// resident process), so it must not start at all in that state.
	if !cfg.Token.Present() {
		return errors.New("no Service Token configured: set " + config.EnvTokenFile +
			" or " + config.EnvClientID + "/" + config.EnvClientSecret + " (this is a configuration error, so run exits instead of retrying)")
	}
	if _, err := cfg.EnsureStateDir(); err != nil {
		return err
	}

	store, err := dispatch.NewFileStore(filepath.Join(cfg.StateDir, "outbox.json"), *outboxLimit)
	if err != nil {
		return err
	}

	cli := orca.New(cfg.OrcaBin)
	cli.OrcaOn = cfg.OrcaOn
	configureCLI(cli, cfg, *sanitizeOrcaEnv)

	// Without a targets file the daemon drives this computer's Orca, as before.
	// With one, each bot is sent through the executor whose Orca holds it
	// directly (see internal/fleet), and this computer's Orca serves the mailbox.
	var port relay.OrcaPort = cli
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
		fl, err := buildFleet(specs, cfg.OrcaBin, func(c *orca.OrcaCliAdapter) { configureCLI(c, cfg, *sanitizeOrcaEnv) }, cli)
		if err != nil {
			return err
		}
		port = fl
		ensureOne = fl.EnsureTool
		logf("executors: %d configured (%s)", len(specs), executorNames(specs))
	}

	// The engine, the resolver and the loop are all driven by the ports in
	// daemon/internal/relay. Here only the real implementations are bound: the
	// Orca CLI behind DeliveryPort, the outbox file and the WebSocket transport.
	// The local E2E test binds fakes to the same constructors (see
	// local_e2e_test.go).
	engine, resolver := relay.NewEngine(relay.EngineOptions{
		Delivery:    relay.OrcaDelivery{Orca: port},
		Orca:        port,
		State:       store,
		Clock:       wallClock{},
		SnapshotTTL: cfg.SnapshotTTL,
		SelfBotID:   cfg.SelfBotID,
		SendType:    cfg.SendType,
		ToolName:    cfg.ToolName,
		DryRun:      *dryRun,
	})

	// The socket is created below (it needs the token and the hello hook), but
	// the local MCP server is already serving by then: a bot answer recorded
	// through `send_message` must also reach the router as its own message, and
	// that needs the client. The sink is set once the client exists; until
	// then sending fails with a message and the answer stays in the outbox.
	replies := &replySink{}

	mcpServer, err := localmcp.New(localmcp.Options{
		Addr:       cfg.MCPAddr,
		TokenPath:  cfg.MCPTokenPath,
		ServerName: normalizedToolName(cfg.ToolName),
		Version:    Version,
		Accept:     acceptReply(engine, replies.deliver, logf),
		Log:        logf,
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

	headers := dialHeaders(cfg)
	logf("connecting as host %q (the Worker keys this daemon by it)", cfg.HostName)

	// Registration is the daemon's responsibility (design 2.2): the Local MCP
	// tool is how a bot answers without a mailbox. It runs once now and again
	// for every bot snapshot the loop obtains (hello, bots_refresh), which is
	// where a bot added while the daemon runs is picked up. It is idempotent:
	// `toolNameTaken` counts as registered, and a bot already handled is skipped.
	var ensureTools func(ctx context.Context, bots []orca.Bot)
	if *registerTools && !*dryRun {
		registrar := newToolRegistrar(ensureOne, mcpServer.URLFor, cfg.ToolName, logf)
		if snap, err := resolver.Snapshot(ctx); err == nil {
			registrar.Ensure(ctx, snap.Bots)
		} else {
			logf("tool registration is waiting for the bot list: %v", err)
		}
		ensureTools = registrar.Ensure
	} else if !*dryRun {
		logf("warning: automatic tool registration is off; configure the tool for new bot sessions or set --orca-mailbox")
	}

	// The mailbox is the fallback reply path, and it is opt-in: it is read only
	// when a terminal handle was given explicitly. Without it the Local MCP tool
	// is the only source of answers (the durable one).
	replyPorts := mailboxPorts(port, cfg.OrcaMailbox, logf)
	if len(replyPorts) > 0 {
		logf("mailbox reply polling is on; the mcp tool remains the primary path")
	} else {
		logf("mailbox reply polling is off; replies come from the mcp tool only")
	}

	transport := relay.DialTransport{Dial: wss.DefaultDialer}
	// client.Run (inside relay.Run) is the resident loop: it reconnects on a
	// refused dial, a dropped socket, a rejected credential or a failing
	// heartbeat, and only returns when the context is cancelled.
	return relay.Run(ctx, relay.Options{
		Engine:        engine,
		Resolver:      resolver,
		URL:           cfg.WorkerURL,
		Headers:       headers,
		ClientID:      cfg.Token.ClientID.Value(),
		DeviceName:    cfg.DeviceName,
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		DaemonVersion: Version,
		Replies:       replyPorts,
		ReplyPoll:     cfg.ReplyPoll,
		Heartbeat:     cfg.Heartbeat,
		BaseDelay:     cfg.ReconnectBase,
		MaxDelay:      cfg.ReconnectMax,
		Clock:         wallClock{},
		Log:           logf,
		Transport:     transport,
		EnsureTools:   ensureTools,
		OnClient: func(send func(any) error) {
			replies.set(func(frame wire.Reply) error { return send(frame) })
		},
	})
}

func mailboxPorts(cli relay.OrcaPort, terminal string, log func(string, ...any)) []relay.ReplyPort {
	if terminal == "" {
		return nil
	}
	return []relay.ReplyPort{&relay.MailboxReplies{Orca: cli, Terminal: terminal, Log: log}}
}

// dialHeaders is what the WebSocket handshake carries: the Service Token, and the
// host name, so that daemons sharing one token stay separate devices in the Worker.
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

// wallClock is the production Clock for the relay loop.
type wallClock struct{}

// Now implements relay.Clock.
func (wallClock) Now() time.Time { return time.Now() }

// replySink is the one piece of state the local MCP server and the WebSocket
// share. The MCP server starts serving before the socket exists, so the send
// function is installed afterwards; the mutex is what makes that handover
// safe (the MCP handler runs on its own goroutines).
type replySink struct {
	mu   sync.RWMutex
	send func(wire.Reply) error
}

func (s *replySink) set(send func(wire.Reply) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.send = send
}

func (s *replySink) deliver(frame wire.Reply) error {
	s.mu.RLock()
	send := s.send
	s.mu.RUnlock()
	if send == nil {
		return errors.New("the WebSocket is not connected yet")
	}
	return send(frame)
}

// acceptReply turns the Local MCP `send_message` into an outbox record plus one
// `reply` frame. The frame is what makes the answer its own message on the
// router; a failure to write it is logged, not returned, because the answer is
// already recorded and a bot retrying would only hit the duplicate path.
func acceptReply(engine *dispatch.Engine, send func(wire.Reply) error,
	logf func(string, ...any)) func(context.Context, string, string, string) (localmcp.Accepted, error) {

	if logf == nil {
		logf = func(string, ...any) {}
	}
	return func(ctx context.Context, replyTo, content, kind string) (localmcp.Accepted, error) {
		out, err := engine.RecordReply(ctx, replyTo, content, kind)
		if err != nil {
			return localmcp.Accepted{}, err
		}
		accepted := localmcp.Accepted{
			MessageID: out.Record.MessageID,
			RequestID: out.Record.RequestID,
			State:     string(out.Record.State),
			Duplicate: out.Duplicate,
		}
		if frame, ok := out.Frame(); ok && send != nil {
			if err := send(frame); err != nil {
				logf("reply frame for %s: %v", out.Record.MessageID, err)
			}
		}
		return accepted, nil
	}
}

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
