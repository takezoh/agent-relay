// Package device is the Orca device: it declares Orca bots as Agents and
// delivers their mail through the Orca CLI and a Local MCP server. It is hosted
// by the generic daemon host (internal/host).
package device

import (
	"context"
	"errors"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/host"
	"github.com/takezoh/agent-relay/daemon/internal/threadchat"
)

// Options is the Orca device configuration.
type Options struct {
	Resolver *agents.Resolver
	Declare  func(ctx context.Context, bots []orca.Bot) []contract.Agent
	Delivery DeliveryPort
	// ToolName is the Local MCP server name the mail tells the bot to use.
	ToolName string
	// Chats maps relay threads to bot chats.
	Chats *threadchat.Book
	// StateDir holds saved attachments.
	StateDir string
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
	caller *host.Caller
	worker *worker
	files  attachmentStore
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
	return contract.NewHello(contract.Device{
		Name:     d.opts.DeviceName,
		Platform: d.opts.Platform,
		Version:  d.opts.DaemonVersion,
	}, d.declare(ctx, snap.Bots), host.ObservedAt(snap.ObservedAt)), nil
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
	agents := d.declare(ctx, snap.Bots)
	d.logf("bot list refreshed: %d bot(s), %d declared", len(snap.Bots), len(agents))
	return contract.NewAgentsSnapshot(agents, host.ObservedAt(snap.ObservedAt))
}

// Notify implements host.Device.
func (d *Device) Notify(agentID string) {
	if d.worker != nil {
		d.worker.Notify(agentID)
	}
}

// OnCaller implements host.Device: it starts the hand-over worker and the
// attachment cleanup once the router caller exists.
func (d *Device) OnCaller(ctx context.Context, caller *host.Caller) {
	d.caller = caller
	d.files = attachmentStore{dir: d.opts.StateDir, caller: caller}
	if d.opts.StateDir != "" {
		go d.files.cleanupLoop(ctx, d.logf)
	}
	d.worker = newWorker(RouterInbox{Caller: caller}, OrcaHandover{
		Files:    d.files,
		Resolver: d.opts.Resolver,
		Delivery: d.opts.Delivery,
		ToolName: d.opts.ToolName,
		Chats:    d.opts.Chats,
		Log:      d.logf,
	}, d.logf)
	go d.worker.run(ctx)
}

// ToolCall implements host.Device. The Orca device declares no tools.
func (d *Device) ToolCall(frame contract.Inbound) contract.ToolResult {
	return host.ToolCallAnswer(frame)
}

func (d *Device) declare(ctx context.Context, bots []orca.Bot) []contract.Agent {
	if d.opts.Declare == nil {
		return agents.Agents(bots)
	}
	return d.opts.Declare(ctx, bots)
}

// Compile-time check.
var _ host.Device = (*Device)(nil)
