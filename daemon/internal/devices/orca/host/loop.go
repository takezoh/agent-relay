package host

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/threadchat"
	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// Options is everything the loop needs.
type Options struct {
	// Resolver reads `orca bot list` (required). The bots are the Agents.
	Resolver *agents.Resolver
	// Declare turns a bot list into the Agents the daemon declares. The daemon
	// registers its Local MCP tool there and declares only the bots that can
	// answer through it (a bot without an identifiable send path is not an
	// Agent). Nil declares every bot.
	Declare func(ctx context.Context, bots []orca.Bot) []contract.Agent
	// Delivery hands a message to a bot (required): OrcaDelivery in production.
	Delivery DeliveryPort
	// ToolName is the Local MCP server name the mail tells the bot to use.
	ToolName string
	// Chats maps relay threads to bot chats (see OrcaHandover.Chats).
	Chats *threadchat.Book

	// URL is the router's /device/ws endpoint.
	URL      string
	StateDir string
	// Headers carry the Access Service Token and the host name (never logged).
	Headers http.Header
	// Device labels sent in hello.
	DeviceName    string
	Platform      string
	DaemonVersion string

	Heartbeat   time.Duration
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	CallTimeout time.Duration

	Log       func(format string, args ...any)
	Transport TransportPort
	// OnCaller hands the router caller to the Local MCP server, which relays
	// the bots' tool calls through it.
	OnCaller func(*Caller)
}

func (o *Options) defaults() error {
	if o.Resolver == nil {
		return errors.New("relay: a bot resolver is required")
	}
	if o.Delivery == nil {
		return ErrNoDeliveryPort
	}
	if o.Transport == nil {
		return errors.New("relay: a transport port is required")
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	return nil
}

// Run connects, declares the bots, and hands their mail over until ctx is
// cancelled. The wss client reconnects on its own: only cancellation or a
// configuration error ends it.
func Run(ctx context.Context, opts Options) error {
	if err := opts.defaults(); err != nil {
		return err
	}
	l := &loop{opts: opts, logf: opts.Log}
	client, err := transport.New(transport.Options{
		URL:       opts.URL,
		Headers:   opts.Headers,
		Heartbeat: opts.Heartbeat,
		BaseDelay: opts.BaseDelay,
		MaxDelay:  opts.MaxDelay,
		Dial:      opts.Transport.Connect,
		Log:       opts.Log,
		Hello:     l.hello,
		OnFrame:   l.onFrame,
	})
	if err != nil {
		return err
	}
	l.caller = NewCaller(client.Send, opts.CallTimeout)
	if opts.OnCaller != nil {
		opts.OnCaller(l.caller)
	}
	files := attachmentStore{dir: opts.StateDir, caller: l.caller}
	if opts.StateDir != "" {
		go files.cleanupLoop(ctx, opts.Log)
	}
	l.worker = newWorker(RouterInbox{Caller: l.caller}, OrcaHandover{
		Files:    files,
		Resolver: opts.Resolver,
		Delivery: opts.Delivery,
		ToolName: opts.ToolName,
		Chats:    opts.Chats,
		Log:      opts.Log,
	}, opts.Log)
	go l.worker.run(ctx)

	if err := client.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	l.logf("shutting down")
	return nil
}

type loop struct {
	opts   Options
	logf   func(string, ...any)
	caller *Caller
	worker *worker
}

// hello runs once per connection. The bot list is re-read (connect and
// reconnect are observations), and the calls still waiting on the previous
// socket are ended: their answers can no longer arrive.
func (l *loop) hello(ctx context.Context) (contract.Hello, error) {
	l.caller.FailAll()
	snap, err := l.opts.Resolver.Refresh(ctx)
	if err != nil {
		l.logf("bot list failed during hello: %v", err)
		if cached, ok := l.opts.Resolver.Cached(); ok {
			snap = cached
		} else {
			snap = agents.Snapshot{}
		}
	}
	return contract.NewHello(contract.Device{
		Name:     l.opts.DeviceName,
		Platform: l.opts.Platform,
		Version:  l.opts.DaemonVersion,
	}, l.declare(ctx, snap.Bots), observedAt(snap.ObservedAt)), nil
}

func (l *loop) declare(ctx context.Context, bots []orca.Bot) []contract.Agent {
	if l.opts.Declare == nil {
		return agents.Agents(bots)
	}
	return l.opts.Declare(ctx, bots)
}

// onFrame runs inside the socket's read loop, so it must not wait on the
// router: notify only schedules a pass, and agent_result only wakes a waiting
// call.
func (l *loop) onFrame(ctx context.Context, frame contract.Inbound) (any, error) {
	switch frame.Type {
	case contract.TypeNotify:
		l.worker.Notify(frame.AgentID)
		return nil, nil
	case contract.TypeAgentResult:
		if !l.caller.Resolve(frame) {
			l.logf("late agent_result %s ignored", frame.CallID)
		}
		return nil, nil
	case contract.TypeAgentsRefresh:
		return AgentsRefresh(ctx, l.opts.Resolver, func(bots []orca.Bot) []contract.Agent {
			return l.declare(ctx, bots)
		}, l.logf), nil
	case contract.TypeToolCall:
		return ToolCallAnswer(frame), nil
	case contract.TypeWelcome:
		l.logf("welcome: device %s, %d agent(s) declared", frame.DeviceID, frame.Agents)
		return nil, nil
	case contract.TypeError:
		l.logf("router error %s: %s", frame.Code, ShortText(frame.Message))
		return nil, nil
	case contract.TypePong:
		return nil, nil
	default:
		l.logf("ignoring unknown frame %q", frame.Type)
		return nil, nil
	}
}

// AgentsRefresh answers agents_refresh: the fresh Agent list, or the reason it
// could not be read, so the router can mark its list stale instead of serving
// it as current.
func AgentsRefresh(ctx context.Context, resolver *agents.Resolver, declare func([]orca.Bot) []contract.Agent,
	logf func(string, ...any)) any {

	snap, err := resolver.Refresh(ctx)
	if err != nil {
		code := "bot_list_failed"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, orca.ErrTimeout) {
			code = "cli_timeout"
		}
		logf("bot list refresh failed: %v", err)
		return contract.NewAgentsRefreshFailed(code, err.Error())
	}
	agents := declare(snap.Bots)
	logf("bot list refreshed: %d bot(s), %d declared", len(snap.Bots), len(agents))
	return contract.NewAgentsSnapshot(agents, observedAt(snap.ObservedAt))
}

// observedAt renders a snapshot time as RFC 3339, or "" when there is no
// observation to claim.
func observedAt(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

// ShortText keeps a router-provided message one log line long.
func ShortText(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}
