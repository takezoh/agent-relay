package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/takezoh/agent-relay/adapters/orca"
	"github.com/takezoh/agent-relay/daemon/internal/device"
	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
	"github.com/takezoh/agent-relay/daemon/internal/localmcp"
	"github.com/takezoh/agent-relay/daemon/internal/wire"
	"github.com/takezoh/agent-relay/daemon/internal/wss"
)

// EngineOptions wires the pure state machine to the ports. It is the single
// place where the delivery logic is bound to side effects, shared by the daemon
// and the local end-to-end test.
type EngineOptions struct {
	// Delivery is how a message leaves (design 2.1). When nil, it is built from
	// Orca (the same adapter, behind the port).
	Delivery DeliveryPort
	// Orca supplies the bot snapshot (`bot list`) and, when used, the mailbox.
	Orca        OrcaPort
	State       StatePort
	Clock       Clock
	SnapshotTTL time.Duration
	SelfBotID   string
	SendType    string
	ToolName    string
	DryRun      bool
}

// NewEngine builds the dispatch engine and the bot-snapshot resolver. Both are
// pure with respect to the outside world: they call the ports, and the engine
// reads and writes the state port. The engine never sees an Orca request type:
// its Send function is the DeliveryPort, adapted to the request the state
// machine has.
func NewEngine(opts EngineOptions) (*dispatch.Engine, *device.Resolver) {
	clock := opts.Clock
	if clock == nil {
		clock = wallClock{}
	}
	delivery := opts.Delivery
	if delivery == nil {
		delivery = OrcaDelivery{Orca: opts.Orca}
	}
	resolver := device.New(opts.Orca.BotList, opts.SnapshotTTL)
	resolver.Now = clock.Now
	engine := &dispatch.Engine{
		Resolve: func(ctx context.Context, id, name string) (dispatch.Target, error) {
			bot, err := resolver.Resolve(ctx, id, name)
			return dispatch.Target{ID: bot.ID, Name: bot.Name}, err
		},
		Send: func(ctx context.Context, req dispatch.SendRequest) (dispatch.SendResult, error) {
			receipt, err := delivery.Deliver(ctx, Delivery{
				MessageID: req.MessageID,
				BotID:     req.BotID,
				BotName:   req.BotName,
				Subject:   req.Subject,
				Body:      req.Body,
			})
			if err != nil {
				return dispatch.SendResult{}, err
			}
			return dispatch.SendResult{Receipt: receipt.Ref}, nil
		},
		Store:     opts.State,
		SelfBotID: opts.SelfBotID,
		SendType:  opts.SendType,
		DryRun:    opts.DryRun,
		ReplyHint: ReplyHint(opts.ToolName),
		Now:       clock.Now,
	}
	return engine, resolver
}

// Options is everything the loop needs. The engine and resolver come from
// NewEngine; the transport is the other side effect the loop itself drives.
type Options struct {
	// Engine and Resolver are required (see NewEngine).
	Engine   *dispatch.Engine
	Resolver *device.Resolver

	// URL is the Worker's /ws/device endpoint (used for the connection and logs).
	URL string
	// Headers carry the Access Service Token (never logged).
	Headers http.Header
	// Device identity, as sent in `hello`.
	ClientID      string
	DeviceName    string
	Platform      string
	DaemonVersion string
	// Replies are the answer sources the loop drains (the mailbox fallback).
	// Empty means no polling: the Local MCP tool answers push through OnClient.
	Replies []ReplyPort
	// SelfBotID makes send add `--chat new` for this device's own bot.
	SelfBotID string
	// SendType is `orca orchestration send --type`.
	SendType string
	// ToolName is the Local MCP server name registered with bots.
	ToolName string
	// EnsureTools is called with every bot snapshot the loop obtains (hello and
	// bots_refresh). The daemon registers its Local MCP tool there (design 2.2:
	// registration is the daemon's responsibility). Nil disables it.
	EnsureTools func(ctx context.Context, bots []orca.Bot)
	// DryRun plans the CLI call instead of running it.
	DryRun bool

	ReplyPoll time.Duration
	Heartbeat time.Duration
	BaseDelay time.Duration
	MaxDelay  time.Duration

	Clock     Clock
	Log       func(format string, args ...any)
	Transport TransportPort
	// OnClient hands the send function to the caller once the socket exists
	// (the Local MCP server reports bot answers through it).
	OnClient func(send func(any) error)
}

func (o *Options) defaults() error {
	if o.Engine == nil || o.Resolver == nil {
		return errors.New("relay: an engine and a resolver are required (see NewEngine)")
	}
	if o.Transport == nil {
		return errors.New("relay: a transport port is required")
	}
	if o.Clock == nil {
		o.Clock = wallClock{}
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	return nil
}

type wallClock struct{}

func (wallClock) Now() time.Time { return time.Now() }

// Run connects, serves dispatches and replies until ctx is cancelled. It reuses
// the wss client's reconnect policy (see internal/wss): only cancellation or a
// configuration failure ends it.
func Run(ctx context.Context, opts Options) error {
	if err := opts.defaults(); err != nil {
		return err
	}
	logf := opts.Log

	resolver, engine := opts.Resolver, opts.Engine
	loop := &loop{opts: opts, logf: logf, resolver: resolver, engine: engine}

	client, err := wss.New(wss.Options{
		URL:       opts.URL,
		Headers:   opts.Headers,
		Heartbeat: opts.Heartbeat,
		BaseDelay: opts.BaseDelay,
		MaxDelay:  opts.MaxDelay,
		Dial:      opts.Transport.Connect,
		Log:       logf,
		Hello:     loop.hello,
		OnFrame:   loop.onFrame,
	})
	if err != nil {
		return err
	}
	loop.client = client
	if opts.OnClient != nil {
		opts.OnClient(client.Send)
	}

	// Two-stage ack: the daemon-stage ack is written before the Orca CLI runs,
	// and a failure to write it aborts the attempt (nothing is sent for a
	// dispatch whose result could not be reported). One read loop, one socket,
	// so the Worker sees daemon -> orca in that order.
	engine.OnReceived = func(rec *dispatch.Record) error {
		if err := client.Send(wire.NewDaemonAck(rec.MessageID)); err != nil {
			logf("daemon ack for %s failed (%v); not running the CLI for this attempt", rec.MessageID, err)
			return err
		}
		logf("received %s (daemon ack)", rec.MessageID)
		return nil
	}

	if len(opts.Replies) > 0 {
		go func() {
			err := DrainReplies(ctx, opts.Replies, engine,
				func(reply wire.Reply) error { return client.Send(reply) },
				opts.ReplyPoll, logf)
			if err != nil && ctx.Err() == nil {
				logf("reply polling stopped: %v", err)
			}
		}()
	}

	if err := client.Run(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	logf("shutting down")
	return nil
}

// ReplyHint appends the reply contract to each dispatched body: it is how a bot
// learns the reply_to value the local MCP tool accepts. Pure (record + name).
func ReplyHint(toolName string) func(rec *dispatch.Record) string {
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

// BotsRefresh answers a `bots_refresh` request: the fresh snapshot, or the
// reason it could not be read (the Worker must be able to mark the stored
// snapshot stale instead of serving it as current).
func BotsRefresh(ctx context.Context, resolver *device.Resolver, logf func(string, ...any)) any {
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

// loop is the frame handler: everything it touches is a port or a pure call.
type loop struct {
	opts     Options
	logf     func(string, ...any)
	resolver *device.Resolver
	engine   *dispatch.Engine
	client   *wss.Client
}

func (l *loop) hello(ctx context.Context) (wire.Hello, error) {
	// Connect and reconnect both trigger one observation (protocol/README), so
	// the list is re-read here instead of served from the TTL cache. A failed
	// read must not keep the socket down: the daemon sends the snapshot it has.
	snap, err := l.resolver.Refresh(ctx)
	if err != nil {
		l.logf("bot list failed during hello: %v", err)
		if cached, ok := l.resolver.Cached(); ok {
			snap = cached
		} else {
			snap = device.Snapshot{}
		}
	}
	l.ensureTools(ctx, snap.Bots)
	return wire.NewHello(wire.Device{
		ClientID:      l.opts.ClientID,
		Name:          l.opts.DeviceName,
		Platform:      l.opts.Platform,
		DaemonVersion: l.opts.DaemonVersion,
	}, device.Payload(snap.Bots), observedAt(snap.ObservedAt)), nil
}

func (l *loop) onFrame(ctx context.Context, frame wire.Inbound) (any, error) {
	switch frame.Type {
	case wire.TypeBotsRefresh:
		return l.botsRefresh(ctx), nil
	case wire.TypeError:
		return l.routerError(frame), nil
	}

	out := l.engine.HandleDispatch(ctx, frame)
	if out.Err != nil {
		l.logf("outbox write failed: %v", out.Err)
	}
	if out.Abort != nil {
		return nil, out.Abort
	}
	if out.DryRunArgs != nil {
		l.logf("[dry-run] %s: %s", frame.Message.MessageID, strings.Join(out.DryRunArgs, " "))
		return nil, nil
	}
	switch {
	case out.Ack != nil:
		if out.Duplicate {
			l.logf("duplicate dispatch %s: re-acked (orca %s)", out.Ack.MessageID, out.Ack.OrcaMessageID)
		} else {
			l.logf("delivered %s -> orca %s", out.Ack.MessageID, out.Ack.OrcaMessageID)
		}
	case out.Nack != nil:
		l.logf("nack %s: %s (%s)", out.Nack.MessageID, out.Nack.Reason, out.Nack.Code)
	}
	return out.Frame, nil
}

func (l *loop) botsRefresh(ctx context.Context) any {
	answer := BotsRefresh(ctx, l.resolver, l.logf)
	// A refresh is where a new bot appears: register the tool there too, so a
	// bot added while the daemon runs can answer without a restart.
	if _, ok := answer.(wire.BotsSnapshot); ok {
		if cached, ok := l.resolver.Cached(); ok {
			l.ensureTools(ctx, cached.Bots)
		}
	}
	return answer
}

// ensureTools registers the Local MCP tool with the bots the daemon discovered.
//
// It runs inside hello/bots_refresh on purpose: a dispatch can arrive right
// after hello, and the bot needs the tool to answer it. Every call is bounded
// by the adapter's CLI timeout and skips bots already registered, so the cost
// is one `bot tools add` per bot per process.
func (l *loop) ensureTools(ctx context.Context, bots []orca.Bot) {
	if l.opts.EnsureTools == nil || len(bots) == 0 {
		return
	}
	l.opts.EnsureTools(ctx, bots)
}

func (l *loop) routerError(frame wire.Inbound) any {
	result, err := l.engine.HandleRouterError(frame)
	switch {
	case result.Record == nil:
		l.logf("router error %s: %s (no matching relay message)", frame.Code, ShortText(frame.MessageText))
	case result.MarkedUnknown:
		l.logf("router error %s for %s: delivery marked unknown", frame.Code, result.Record.MessageID)
	default:
		l.logf("router error %s for %s: %s (state %s kept)", frame.Code, result.Record.MessageID, ShortText(frame.MessageText), result.Record.State)
	}
	if err != nil {
		l.logf("router error %s: %v", frame.Code, err)
	}
	return nil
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
