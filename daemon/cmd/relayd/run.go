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
	fs.StringVar(&cf.values.TokenFile, "token-file", "", "JSON Service Token file, mode 0600 (env "+config.EnvTokenFile+")")
	fs.StringVar(&cf.values.StateDir, "state-dir", "", "state directory (env "+config.EnvStateDir+")")
	fs.StringVar(&cf.values.OrcaBin, "orca", "", "Orca CLI executable (env "+config.EnvOrcaBin+")")
	fs.StringVar(&cf.values.OrcaOn, "orca-on", "", "Orca server that owns the target bots, passed as --on (env "+config.EnvOrcaOn+"; empty = discover from bot list or the send error)")
	fs.StringVar(&cf.values.SelfBotID, "self-bot-id", "", "this device's own bot UUID (env "+config.EnvSelfBotID+")")
	fs.StringVar(&cf.values.OrcaFrom, "orca-from", "", "Orca terminal handle for reply polling (env "+config.EnvOrcaFrom+")")
	fs.StringVar(&cf.values.MCPAddr, "mcp-addr", "", "loopback address for the local MCP server (env "+config.EnvMCPAddr+")")
	fs.StringVar(&cf.values.ToolName, "tool-name", "", "fixed MCP server name registered with bots (env "+config.EnvToolName+")")
	fs.StringVar(&cf.values.SendType, "send-type", "", "orca orchestration send --type (env "+config.EnvSendType+", default "+config.DefaultSendType+")")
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
	dryRun := fs.Bool("dry-run", false, "plan Orca calls without running them")
	registerTools := fs.Bool("register-tools", false, "register the local MCP tool with every bot (off by default; it changes bot settings)")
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
	if cfg.OrcaFrom == "" {
		logf("warning: %s is not set, so bot replies are not read from the Orca mailbox; only send_message can answer", config.EnvOrcaFrom)
	}

	store, err := dispatch.NewFileStore(filepath.Join(cfg.StateDir, "outbox.json"), *outboxLimit)
	if err != nil {
		return err
	}

	cli := orca.New(cfg.OrcaBin)
	cli.OrcaOn = cfg.OrcaOn
	cli.Log = logf
	cli.Timeout = cfg.OrcaTimeout
	cli.SendTimeout = cfg.SendTimeout
	cli.CheckPeriod = cfg.CheckTimeout
	cli.From = cfg.OrcaFrom
	cli.SelfBotID = cfg.SelfBotID
	cli.ToolName = cfg.ToolName
	cli.MessageType = cfg.SendType

	// The engine, the resolver and the loop are all driven by the ports in
	// daemon/internal/relay. Here only the real implementations are bound: the
	// Orca CLI, the outbox file and the WebSocket transport. The local E2E test
	// binds fakes to the same constructors (see local_e2e_test.go).
	engine, resolver := relay.NewEngine(relay.EngineOptions{
		Orca:        cli,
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

	if *registerTools {
		snap, err := resolver.Snapshot(ctx)
		if err != nil {
			logf("skipping tool registration: %v", err)
		} else {
			for _, bot := range snap.Bots {
				if err := cli.EnsureTool(ctx, bot.Name, mcpServer.URL()); err != nil {
					logf("tool registration for %s failed: %v", bot.Name, err)
					continue
				}
				logf("tool %s registered with %s", cfg.ToolName, bot.Name)
			}
		}
	}

	headers := http.Header{}
	for name, value := range cfg.Token.Headers() {
		headers.Set(name, value)
	}

	transport := relay.DialTransport{Dial: wss.DefaultDialer}
	// client.Run (inside relay.Run) is the resident loop: it reconnects on a
	// refused dial, a dropped socket, a rejected credential or a failing
	// heartbeat, and only returns when the context is cancelled.
	return relay.Run(ctx, relay.Options{
		Engine:        engine,
		Resolver:      resolver,
		Orca:          cli,
		URL:           cfg.WorkerURL,
		Headers:       headers,
		ClientID:      cfg.Token.ClientID.Value(),
		DeviceName:    cfg.DeviceName,
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		DaemonVersion: Version,
		Terminal:      cfg.OrcaFrom,
		ReplyPoll:     cfg.ReplyPoll,
		Heartbeat:     cfg.Heartbeat,
		BaseDelay:     cfg.ReconnectBase,
		MaxDelay:      cfg.ReconnectMax,
		Clock:         wallClock{},
		Log:           logf,
		Transport:     transport,
		OnClient: func(send func(any) error) {
			replies.set(func(frame wire.Reply) error { return send(frame) })
		},
	})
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
