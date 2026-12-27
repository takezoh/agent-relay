// Package host is the daemon's resident loop: one WebSocket to the router,
// carrying Agent calls and results. It is device-neutral; a Device supplies
// the Agent list, delivery and notify handling.
package host

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// Device is one device hosted by the daemon. The host owns the router
// connection, the Agent-call matcher and the frame loop; the device owns what
// the Agents are and how their messages are delivered.
type Device interface {
	// Hello returns the hello frame for a new connection.
	Hello(ctx context.Context) (contract.Hello, error)
	// Refresh answers agents_refresh with an AgentsSnapshot or an
	// AgentsRefreshFailed frame.
	Refresh(ctx context.Context) any
	// Notify records that an Agent has unread messages. It must not block.
	Notify(agentID string)
	// OnCaller gives the device the router caller and starts its background
	// work (delivery passes, attachment cleanup).
	OnCaller(ctx context.Context, caller *Caller)
	// ToolCall answers a tool_call from the router. It may block; the host
	// calls it off the read loop with a context bounded by the call's deadline.
	ToolCall(ctx context.Context, frame contract.Inbound) contract.ToolResult
}

// Options is everything the loop needs.
type Options struct {
	// URL is the router's /device/ws endpoint.
	URL string
	// Headers carry the Access Service Token and the host name (never logged).
	Headers http.Header

	Heartbeat   time.Duration
	BaseDelay   time.Duration
	MaxDelay    time.Duration
	CallTimeout time.Duration

	Log       func(format string, args ...any)
	Transport TransportPort
	// Device is the hosted device.
	Device Device
	// OnCaller hands the router caller to the Local MCP server, which relays
	// the Agents' tool calls through it.
	OnCaller func(*Caller)
}

func (o *Options) defaults() error {
	if o.Device == nil {
		return errors.New("relay: a device is required")
	}
	if o.Transport == nil {
		return errors.New("relay: a transport port is required")
	}
	if o.Log == nil {
		o.Log = func(string, ...any) {}
	}
	return nil
}

// Run connects and serves until ctx is cancelled. The wss client reconnects on
// its own: only cancellation or a configuration error ends it.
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
	l.tools = newToolRunner(client.Send, opts.Log)
	opts.Device.OnCaller(ctx, l.caller)
	if opts.OnCaller != nil {
		opts.OnCaller(l.caller)
	}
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
	tools  *toolRunner
}

func (l *loop) hello(ctx context.Context) (contract.Hello, error) {
	l.caller.FailAll()
	l.tools.newConnection(ctx)
	return l.opts.Device.Hello(ctx)
}

// onFrame runs inside the socket's read loop, so it must not wait on the
// router: notify only schedules a device pass, and call_result only wakes a
// waiting call.
func (l *loop) onFrame(ctx context.Context, frame contract.Inbound) (any, error) {
	switch frame.Type {
	case contract.TypeNotify:
		l.opts.Device.Notify(frame.AgentID)
		return nil, nil
	case contract.TypeCallResult:
		if !l.caller.Resolve(frame) {
			l.logf("late call_result %s ignored", frame.CallID)
		}
		return nil, nil
	case contract.TypeAgentsRefresh:
		return l.opts.Device.Refresh(ctx), nil
	case contract.TypeToolCall:
		l.tools.start(l.opts.Device, frame)
		return nil, nil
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
