package host

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// toolConcurrency is how many device tool calls may run at once. A call waits
// for a slot; if its deadline passes while it waits it is answered busy and
// never runs.
const toolConcurrency = 4

// toolRunner runs device tool calls off the socket read loop and writes their
// results through the transport client. Each connection has its own context:
// a new hello cancels the previous one, and a result from an old connection is
// dropped instead of being sent on the new socket.
type toolRunner struct {
	send  func(any) error
	logf  func(string, ...any)
	slots chan struct{}

	mu       sync.Mutex
	connID   uint64
	connCtx  context.Context
	connStop context.CancelFunc
}

func newToolRunner(send func(any) error, logf func(string, ...any)) *toolRunner {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &toolRunner{
		send:  send,
		logf:  logf,
		slots: make(chan struct{}, toolConcurrency),
	}
}

// newConnection replaces the connection context. Calls started under the old
// context have their context cancelled and their result dropped.
func (r *toolRunner) newConnection(parent context.Context) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.connStop != nil {
		r.connStop()
	}
	ctx, cancel := context.WithCancel(parent)
	r.connID++
	r.connCtx = ctx
	r.connStop = cancel
}

// start hands one tool_call to a goroutine so the read loop never waits on a
// device tool.
func (r *toolRunner) start(device Device, frame contract.Inbound) {
	r.mu.Lock()
	connID := r.connID
	connCtx := r.connCtx
	r.mu.Unlock()
	if connCtx == nil {
		connCtx = context.Background()
	}
	timeout := defaultToolTimeout
	if frame.TimeoutMS > 0 {
		timeout = time.Duration(frame.TimeoutMS) * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	go r.run(device, frame, connID, connCtx, deadline)
}

func (r *toolRunner) run(device Device, frame contract.Inbound, connID uint64, connCtx context.Context, deadline time.Time) {
	wait := time.Until(deadline)
	if wait <= 0 {
		r.answer(connID, busyResult(frame))
		return
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case r.slots <- struct{}{}:
	case <-timer.C:
		r.answer(connID, busyResult(frame))
		return
	case <-connCtx.Done():
		return
	}
	defer func() { <-r.slots }()
	if connCtx.Err() != nil {
		return
	}
	if !time.Now().Before(deadline) {
		r.answer(connID, busyResult(frame))
		return
	}
	ctx, cancel := context.WithDeadline(connCtx, deadline)
	defer cancel()
	result := device.ToolCall(ctx, frame)
	result.Type = contract.TypeToolResult
	result.CallID = frame.CallID
	r.answer(connID, result)
}

func busyResult(frame contract.Inbound) contract.ToolResult {
	return contract.NewToolResultError(frame.CallID, "busy",
		fmt.Sprintf("The device is busy running %d tool calls; retry %s later.", toolConcurrency, frame.Tool))
}

// answer writes a result if it still belongs to the current connection.
func (r *toolRunner) answer(connID uint64, result contract.ToolResult) {
	r.mu.Lock()
	current := r.connID == connID && r.connCtx != nil && r.connCtx.Err() == nil
	r.mu.Unlock()
	if !current {
		r.logf("tool result %s dropped: connection changed", result.CallID)
		return
	}
	if r.send == nil {
		r.logf("tool result %s not sent: no transport", result.CallID)
		return
	}
	if err := r.send(result); err != nil {
		r.logf("tool result %s not sent: %v", result.CallID, err)
	}
}
