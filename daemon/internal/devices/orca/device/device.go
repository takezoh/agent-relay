// Package device is the Orca device: it declares Orca bots as Agents and
// delivers their mail through the Orca CLI and a Local MCP server. It is hosted
// by the generic daemon host (internal/host).
package device

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/decisions"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
	"github.com/takezoh/agent-relay/daemon/internal/host"
)

// Options is the Orca device configuration.
type Options struct {
	Resolver *agents.Resolver
	Declare  func(ctx context.Context, bots []orca.Bot) []contract.Agent
	Delivery DeliveryPort
	// Items enables the three read-only device tools when set.
	Items ItemsPort
	// Decisions enables decide (with Items) when the daemon can reach Agent
	// Auth.
	Decisions *decisions.Service
	// BriefingCaller is the exact Agent address allowed to call answer. Empty
	// leaves answer undeclared.
	BriefingCaller string
	// Device labels sent in hello.
	DeviceName    string
	Platform      string
	DaemonVersion string
	Log           func(format string, args ...any)
}

// Device implements host.Device for Orca.
type Device struct {
	opts   Options
	logf   func(string, ...any)
	worker *worker

	botsMu sync.RWMutex
	bots   []orca.Bot
}

// New validates the options.
func New(opts Options) (*Device, error) {
	if opts.Resolver == nil {
		return nil, errors.New("orca: a bot resolver is required")
	}
	if opts.Delivery == nil {
		return nil, ErrNoDeliveryPort
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	return &Device{opts: opts, logf: opts.Log}, nil
}

// Hello implements host.Device.
func (d *Device) Hello(ctx context.Context) (contract.Hello, error) {
	snap, err := d.opts.Resolver.Refresh(ctx)
	if err != nil {
		d.logf("bot list failed during hello: %v", err)
		if cached, ok := d.opts.Resolver.Cached(); ok {
			snap = cached
		} else {
			snap = agents.Snapshot{}
		}
	}
	declared := d.rememberDeclared(ctx, snap.Bots)
	var definitions []json.RawMessage
	if d.opts.Items != nil {
		definitions = tools.Definitions(d.opts.Decisions != nil, d.opts.BriefingCaller != "")
	}
	return contract.NewHello(contract.Device{
		Name:     d.opts.DeviceName,
		Platform: d.opts.Platform,
		Version:  d.opts.DaemonVersion,
	}, declared, host.ObservedAt(snap.ObservedAt), definitions), nil
}

// Refresh implements host.Device.
func (d *Device) Refresh(ctx context.Context) any {
	snap, err := d.opts.Resolver.Refresh(ctx)
	if err != nil {
		code := "bot_list_failed"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, orca.ErrTimeout) {
			code = "cli_timeout"
		}
		d.logf("bot list refresh failed: %v", err)
		return contract.NewAgentsRefreshFailed(code, err.Error())
	}
	agents := d.rememberDeclared(ctx, snap.Bots)
	d.logf("bot list refreshed: %d bot(s), %d declared", len(snap.Bots), len(agents))
	return contract.NewAgentsSnapshot(agents, host.ObservedAt(snap.ObservedAt))
}

// Notify implements host.Device.
func (d *Device) Notify(agentID string) {
	if d.worker != nil {
		d.worker.Notify(agentID)
	}
}

// OnCaller implements host.Device: it starts the hand-over worker once the
// router caller exists.
func (d *Device) OnCaller(ctx context.Context, caller *host.Caller) {
	d.worker = newWorker(RouterInbox{Caller: caller}, OrcaHandover{
		Resolver: d.opts.Resolver,
		Delivery: d.opts.Delivery,
	}, d.logf)
	go d.worker.run(ctx)
}

func (d *Device) declare(ctx context.Context, bots []orca.Bot) []contract.Agent {
	if d.opts.Declare == nil {
		return agents.Agents(bots)
	}
	return d.opts.Declare(ctx, bots)
}

// Compile-time check.
var _ host.Device = (*Device)(nil)
