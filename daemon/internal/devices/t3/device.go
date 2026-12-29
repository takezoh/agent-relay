package t3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/host"
)

// listTimeout bounds the tools/list read at hello.
const listTimeout = 60 * time.Second

// Options is the T3 device configuration.
type Options struct {
	Port Port
	// Device labels sent in hello.
	DeviceName    string
	Platform      string
	DaemonVersion string
	Log           func(format string, args ...any)
	Now           func() time.Time
}

// Device implements host.Device for T3. It declares no Agents: any Agent of
// the relay calls its tools with call_device_tool, and T3 runs them with the
// device's session.
type Device struct {
	opts Options
	logf func(string, ...any)
	now  func() time.Time
	memo *memo

	mu       sync.RWMutex
	declared Declaration
	listed   bool
}

// New validates the options.
func New(opts Options) (*Device, error) {
	if opts.Port == nil {
		return nil, errors.New("t3: a T3 port is required")
	}
	logf := opts.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	return &Device{opts: opts, logf: logf, now: now, memo: newMemo(now)}, nil
}

// Hello implements host.Device: it reads T3's tools/list and declares the
// allowed tools. When T3 cannot be read, the last list read is declared again;
// before any read succeeded the hello fails and the host reconnects later.
func (d *Device) Hello(ctx context.Context) (contract.Hello, error) {
	listCtx, cancel := context.WithTimeout(ctx, listTimeout)
	defer cancel()
	listed, err := d.opts.Port.ListTools(listCtx)
	d.mu.Lock()
	switch {
	case err == nil:
		d.declared = Declare(listed)
		d.listed = true
		for _, reason := range d.declared.Skipped {
			d.logf("tool not declared: %s", reason)
		}
	case d.listed:
		d.logf("T3 tools/list failed, declaring the last list again: %v", err)
	default:
		d.mu.Unlock()
		return contract.Hello{}, fmt.Errorf("t3: read the T3 tool list: %w", err)
	}
	tools := d.declared.Tools
	d.mu.Unlock()
	return contract.NewHello(contract.Device{
		Name:     d.opts.DeviceName,
		Platform: d.opts.Platform,
		Version:  d.opts.DaemonVersion,
	}, nil, host.ObservedAt(d.now()), tools), nil
}

// Refresh implements host.Device: the device has no Agents.
func (d *Device) Refresh(context.Context) any {
	return contract.NewAgentsSnapshot(nil, host.ObservedAt(d.now()))
}

// Notify implements host.Device. No Agent lives here, so nothing is notified.
func (d *Device) Notify(agentID string) {
	d.logf("notify for %s ignored: the T3 device declares no Agents", agentID)
}

// OnCaller implements host.Device. The device never calls the router.
func (d *Device) OnCaller(context.Context, *host.Caller) {}

// ToolCall implements host.Device. A tool the device did not declare is
// unknown_tool. A call with a request_id is answered once per (caller,
// request_id) for MemoTTL, and T3 gets a retry key derived from it.
func (d *Device) ToolCall(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	d.mu.RLock()
	tool, ok := d.declared.Names[frame.Tool]
	d.mu.RUnlock()
	if !ok {
		return host.ToolCallAnswer(frame)
	}
	args := frame.Arguments
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	args, err := WithRetryKey(tool, args, frame.Caller, frame.RequestID)
	if err != nil {
		return contract.NewToolResultError(frame.CallID, "invalid_arguments", err.Error())
	}
	if frame.RequestID == "" {
		result, _ := d.call(ctx, frame, args)
		return result
	}
	key := memoKey{caller: frame.Caller, requestID: frame.RequestID}
	remembered, found, running := d.memo.begin(key)
	switch {
	case running:
		return contract.NewToolResultError(frame.CallID, "busy", "A call with this request_id is still running; retry it later for its result.")
	case found:
		remembered.CallID = frame.CallID
		return remembered
	}
	result, answered := d.call(ctx, frame, args)
	d.memo.finish(key, result, answered)
	return result
}

// call runs the tool on T3. answered says whether the result is T3's own
// answer (a result or a JSON-RPC error), as opposed to a failure to reach T3.
func (d *Device) call(ctx context.Context, frame contract.Inbound, args json.RawMessage) (contract.ToolResult, bool) {
	raw, err := d.opts.Port.CallTool(ctx, frame.Tool, args)
	var rpc *RPCError
	switch {
	case errors.As(err, &rpc):
		code := "tool_failed"
		if rpc.Code == rpcInvalidParams {
			code = "invalid_arguments"
		}
		return contract.NewToolResultError(frame.CallID, code, rpc.Message), true
	case err != nil:
		d.logf("%s for %s failed: %v", frame.Tool, frame.Caller, err)
		return contract.NewToolResultError(frame.CallID, "tool_failed", "T3 could not be reached: "+err.Error()), false
	}
	return contract.ToolResult{Type: contract.TypeToolResult, CallID: frame.CallID, OK: true, Result: raw}, true
}
