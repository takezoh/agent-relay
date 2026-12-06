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
	"github.com/takezoh/agent-relay/daemon/internal/device"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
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

	resolver := device.New(cli.BotList, cfg.SnapshotTTL)
	engine := &dispatch.Engine{
		Resolve:   resolver.Resolve,
		Send:      cli.SendDetailed,
		Store:     store,
		SelfBotID: cfg.SelfBotID,
		SendType:  cfg.SendType,
		DryRun:    *dryRun,
		ReplyHint: replyHint(cfg.ToolName),
		Now:       time.Now,
	}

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

	client, err := wss.New(wss.Options{
		URL:       cfg.WorkerURL,
		Headers:   headers,
		Heartbeat: cfg.Heartbeat,
		BaseDelay: cfg.ReconnectBase,
		MaxDelay:  cfg.ReconnectMax,
		Log:       logf,
		Hello: func(ctx context.Context) (wire.Hello, error) {
			// Connect and reconnect both count as an observation trigger
			// (protocol/README: hello / bots_refresh are the only ones), so the
			// list is re-read here instead of served from the TTL cache. A
			// failed read must not keep the socket down: the daemon then sends
			// the last snapshot it saw, with that snapshot's real observed_at.
			snap, err := resolver.Refresh(ctx)
			if err != nil {
				logf("bot list failed during hello: %v", err)
				if cached, ok := resolver.Cached(); ok {
					snap = cached
				} else {
					snap = device.Snapshot{}
				}
			}
			return wire.NewHello(wire.Device{
				ClientID:      cfg.Token.ClientID.Value(),
				Name:          cfg.DeviceName,
				Platform:      runtime.GOOS + "/" + runtime.GOARCH,
				DaemonVersion: Version,
			}, device.Payload(snap.Bots), observedAt(snap.ObservedAt)), nil
		},
		OnFrame: func(ctx context.Context, frame wire.Inbound) (any, error) {
			// The router asks for a fresh inventory when a remote caller wants
			// the current bot list (list_bots with refresh). One request is one
			// `orca bot list --json`; the answer is either the snapshot or the
			// reason it could not be read.
			if frame.Type == wire.TypeBotsRefresh {
				return botsRefreshFrame(ctx, resolver, logf), nil
			}
			if frame.Type == wire.TypeError {
				// A router error must not look like success. HandleRouterError
				// resolves the named id through the outbox and moves the delivery
				// to unknown (a rejected reply keeps reply_received).
				result, err := engine.HandleRouterError(frame)
				switch {
				case result.Record == nil:
					logf("router error %s: %s (no matching relay message)", frame.Code, shortText(frame.MessageText))
				case result.MarkedUnknown:
					logf("router error %s for %s: delivery marked unknown", frame.Code, result.Record.MessageID)
				default:
					logf("router error %s for %s: %s (state %s kept)", frame.Code, result.Record.MessageID, shortText(frame.MessageText), result.Record.State)
				}
				if err != nil {
					logf("router error %s: %v", frame.Code, err)
				}
				return nil, nil
			}
			out := engine.HandleDispatch(ctx, frame)
			if out.Err != nil {
				logf("outbox write failed: %v", out.Err)
			}
			if out.Abort != nil {
				// The daemon-stage ack did not go out; nothing else may be
				// sent for this dispatch (no CLI run, no nack).
				return nil, out.Abort
			}
			if out.DryRunArgs != nil {
				logf("[dry-run] %s: %s", frame.Message.MessageID, strings.Join(out.DryRunArgs, " "))
				return nil, nil
			}
			switch {
			case out.Ack != nil:
				if out.Duplicate {
					logf("duplicate dispatch %s: re-acked (orca %s)", out.Ack.MessageID, out.Ack.OrcaMessageID)
				} else {
					logf("delivered %s -> orca %s", out.Ack.MessageID, out.Ack.OrcaMessageID)
				}
			case out.Nack != nil:
				logf("nack %s: %s (%s)", out.Nack.MessageID, out.Nack.Reason, out.Nack.Code)
			}
			return out.Frame, nil
		},
	})
	if err != nil {
		return err
	}

	replies.set(func(frame wire.Reply) error { return client.Send(frame) })

	// Two-stage ack. The daemon-stage ack is written here, from the read loop,
	// before the Orca CLI runs; the orca-stage ack is returned by the handler
	// and written by the same read loop right after. One goroutine, one socket,
	// so the Worker sees daemon -> orca in that order. If the receipt write
	// fails, the attempt is aborted (Outcome.Abort) instead of sending a message
	// whose result could not be reported.
	engine.OnReceived = func(rec *dispatch.Record) error {
		if err := client.Send(wire.NewDaemonAck(rec.MessageID)); err != nil {
			logf("daemon ack for %s failed (%v); not running the CLI for this attempt", rec.MessageID, err)
			return err
		}
		logf("received %s (daemon ack)", rec.MessageID)
		return nil
	}

	if cfg.OrcaFrom != "" {
		go func() {
			err := dispatch.PollReplies(ctx, cli, engine, cfg.OrcaFrom,
				func(reply wire.Reply) error { return client.Send(reply) },
				cfg.ReplyPoll, logf)
			if err != nil && ctx.Err() == nil {
				logf("reply polling stopped: %v", err)
			}
		}()
	}

	logf("device %q via %s (token: %s), state %s", cfg.DeviceName, redactURL(cfg.WorkerURL), cfg.TokenSource, cfg.StateDir)
	logf("local MCP endpoint: http://%s/t/<token>/mcp (token in %s)", cfg.MCPAddr, cfg.MCPTokenPath)

	// client.Run is the resident loop: it reconnects (exponential backoff) on a
	// refused dial, a dropped socket, a rejected credential or a failing
	// heartbeat, and only returns when the context is cancelled — Ctrl-C or the
	// service manager. Nothing here may turn a connection failure into an exit.
	if err := client.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	logf("shutting down")
	return nil
}

// shortText keeps a router-provided message one log line long; it can be a
// human-readable reason from the Worker, not only a message id.
func shortText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// botsRefreshFrame re-reads the inventory for a `bots_refresh` request. A
// failure is answered with a frame, not silence: the router must be able to
// mark the stored snapshot stale instead of serving it as current.
func botsRefreshFrame(ctx context.Context, resolver *device.Resolver, logf func(string, ...any)) any {
	snap, err := resolver.Refresh(ctx)
	if err != nil {
		code := "bot_list_failed"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, orca.ErrTimeout) {
			code = "cli_timeout"
		}
		logf("bot list refresh failed: %v", err)
		return wire.NewBotsRefreshFailed(code, err.Error())
	}
	logf("bot list refreshed: %d bots", len(snap.Bots))
	return wire.NewBotsSnapshot(device.Payload(snap.Bots), observedAt(snap.ObservedAt))
}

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

// replyHint is the reply contract appended to each dispatched body: it is how
// a bot learns the reply_to value the local MCP tool accepts.
func replyHint(toolName string) func(*dispatch.Record) string {
	tool := "mcp__" + normalizedToolName(toolName) + "__" + localmcp.DefaultToolName
	return func(rec *dispatch.Record) string {
		return fmt.Sprintf("---\n[agent-relay] To reply, call %s with reply_to=%q and your answer in content.", tool, rec.MessageID)
	}
}

func normalizedToolName(name string) string {
	if strings.TrimSpace(name) == "" {
		name = localmcp.DefaultServerName
	}
	return strings.ReplaceAll(name, "-", "_")
}

// observedAt formats an observation time for the wire (RFC 3339, the daemon's
// clock). A zero time means "never observed" and is sent as an absent field, so
// the router keeps the snapshot it already has instead of an empty one.
func observedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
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
