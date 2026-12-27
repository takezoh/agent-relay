package host

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

type toolTestDevice struct {
	mu         sync.Mutex
	notified   []string
	toolCall   func(ctx context.Context, frame contract.Inbound) contract.ToolResult
	helloCalls int
}

func (d *toolTestDevice) Hello(context.Context) (contract.Hello, error) {
	d.mu.Lock()
	d.helloCalls++
	d.mu.Unlock()
	return contract.NewHello(contract.Device{Name: "test"}, nil, "2026-12-24T00:00:00Z", nil), nil
}

func (d *toolTestDevice) Refresh(context.Context) any { return nil }

func (d *toolTestDevice) Notify(agentID string) {
	d.mu.Lock()
	d.notified = append(d.notified, agentID)
	d.mu.Unlock()
}

func (d *toolTestDevice) OnCaller(context.Context, *Caller) {}

func (d *toolTestDevice) ToolCall(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	if d.toolCall != nil {
		return d.toolCall(ctx, frame)
	}
	return contract.ToolResult{OK: true, Result: json.RawMessage(`{}`)}
}

func newToolTestLoop(device Device, logf func(string, ...any)) (*loop, chan any) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	out := make(chan any, 64)
	send := func(frame any) error {
		out <- frame
		return nil
	}
	l := &loop{opts: Options{Device: device}, logf: logf}
	l.caller = NewCaller(send, time.Second)
	l.tools = newToolRunner(send, logf)
	return l, out
}

func toolCallFrame(callID, tool string, timeoutMS int64) contract.Inbound {
	return contract.Inbound{Type: contract.TypeToolCall, CallID: callID, Tool: tool, Caller: "ws:test/bot", TimeoutMS: timeoutMS}
}

func waitForToolResult(t *testing.T, out chan any, callID string, timeout time.Duration) contract.ToolResult {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame := <-out:
			result, ok := frame.(contract.ToolResult)
			if ok && result.CallID == callID {
				return result
			}
		case <-deadline:
			t.Fatalf("no tool_result for %s within %s", callID, timeout)
		}
	}
}

// A device tool that blocks does not hold up notify or call_result handling.
func TestBlockedToolCallDoesNotStopNotifyOrCallResult(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	device := &toolTestDevice{}
	device.toolCall = func(ctx context.Context, frame contract.Inbound) contract.ToolResult {
		close(entered)
		<-release
		return contract.ToolResult{OK: true, Result: json.RawMessage(`{"done":true}`)}
	}
	l, out := newToolTestLoop(device, nil)
	if _, err := l.hello(context.Background()); err != nil {
		t.Fatal(err)
	}

	returned := make(chan struct{})
	go func() {
		_, _ = l.onFrame(context.Background(), toolCallFrame("tc_blocked", "list_items", 5000))
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(time.Second):
		t.Fatal("onFrame blocked on the device tool")
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("the tool never started")
	}

	if _, err := l.onFrame(context.Background(), contract.Inbound{Type: contract.TypeNotify, AgentID: "bot"}); err != nil {
		t.Fatalf("notify: %v", err)
	}
	device.mu.Lock()
	notified := append([]string(nil), device.notified...)
	device.mu.Unlock()
	if len(notified) != 1 || notified[0] != "bot" {
		t.Fatalf("notified = %v", notified)
	}

	type callOutcome struct {
		raw json.RawMessage
		err error
	}
	callDone := make(chan callOutcome, 1)
	go func() {
		raw, err := l.caller.Call(context.Background(), "bot", "list_agents", nil)
		callDone <- callOutcome{raw, err}
	}()
	var pending contract.Call
	select {
	case frame := <-out:
		pending, _ = frame.(contract.Call)
	case <-time.After(time.Second):
		t.Fatal("the caller did not send its call")
	}
	if pending.CallID == "" {
		t.Fatalf("unexpected frame before call: %+v", pending)
	}
	if _, err := l.onFrame(context.Background(), contract.Inbound{
		Type: contract.TypeCallResult, CallID: pending.CallID, OK: true, Result: json.RawMessage(`{"agents":[]}`),
	}); err != nil {
		t.Fatalf("call_result: %v", err)
	}
	select {
	case got := <-callDone:
		if got.err != nil || string(got.raw) != `{"agents":[]}` {
			t.Fatalf("call outcome = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("call_result was not handled while the tool was blocked")
	}

	close(release)
	result := waitForToolResult(t, out, "tc_blocked", time.Second)
	if !result.OK || string(result.Result) != `{"done":true}` {
		t.Fatalf("tool result = %+v", result)
	}
}

// At most four tool calls run at once; a fifth waits for a slot.
func TestFifthConcurrentToolCallWaitsForASlot(t *testing.T) {
	var mu sync.Mutex
	active, maxActive := 0, 0
	started := map[string]bool{}
	entered := make(chan string, 8)
	release := make(chan struct{}, 8)
	device := &toolTestDevice{}
	device.toolCall = func(ctx context.Context, frame contract.Inbound) contract.ToolResult {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		started[frame.CallID] = true
		mu.Unlock()
		entered <- frame.CallID
		select {
		case <-release:
		case <-ctx.Done():
		}
		mu.Lock()
		active--
		mu.Unlock()
		return contract.ToolResult{OK: true, Result: json.RawMessage(`{}`)}
	}
	l, _ := newToolTestLoop(device, nil)
	if _, err := l.hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		_, _ = l.onFrame(context.Background(), toolCallFrame(fmt.Sprintf("tc_%d", i), "list_items", 5000))
	}
	for range 4 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("four tool calls did not start")
		}
	}
	_, _ = l.onFrame(context.Background(), toolCallFrame("tc_4", "list_items", 5000))
	select {
	case id := <-entered:
		t.Fatalf("%s started while four calls were still running", id)
	case <-time.After(60 * time.Millisecond):
	}
	release <- struct{}{}
	select {
	case id := <-entered:
		if id != "tc_4" {
			t.Fatalf("unexpected call started: %s", id)
		}
	case <-time.After(time.Second):
		t.Fatal("the fifth call never started after a slot was released")
	}
	for range 4 {
		release <- struct{}{}
	}
	mu.Lock()
	gotMax := maxActive
	_, fifthRan := started["tc_4"]
	mu.Unlock()
	if gotMax != 4 || !fifthRan {
		t.Fatalf("max active = %d, fifth ran = %v, want 4 and true", gotMax, fifthRan)
	}
}

// A call whose deadline passes while it waits for a slot is answered busy and
// never runs.
func TestCallDeadlineWhileWaitingIsBusyAndNeverRuns(t *testing.T) {
	var mu sync.Mutex
	ran := map[string]bool{}
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	device := &toolTestDevice{}
	device.toolCall = func(ctx context.Context, frame contract.Inbound) contract.ToolResult {
		mu.Lock()
		ran[frame.CallID] = true
		mu.Unlock()
		entered <- struct{}{}
		<-release
		return contract.ToolResult{OK: true, Result: json.RawMessage(`{}`)}
	}
	l, out := newToolTestLoop(device, nil)
	if _, err := l.hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Swallow the four results when they finish.
	for i := range 4 {
		_, _ = l.onFrame(context.Background(), toolCallFrame(fmt.Sprintf("tc_%d", i), "list_items", 5000))
	}
	for range 4 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("the running calls did not start")
		}
	}
	_, _ = l.onFrame(context.Background(), toolCallFrame("tc_busy", "list_items", 40))
	result := waitForToolResult(t, out, "tc_busy", time.Second)
	if result.OK || result.Error == nil || result.Error.Code != "busy" {
		t.Fatalf("result = %+v", result)
	}
	time.Sleep(30 * time.Millisecond)
	mu.Lock()
	busyRan := ran["tc_busy"]
	mu.Unlock()
	if busyRan {
		t.Fatal("the busy call must never run")
	}
	close(release)
}

// The runner sends each result with the call_id of its tool_call.
func TestToolResultIsSentWithItsCallID(t *testing.T) {
	device := &toolTestDevice{}
	device.toolCall = func(ctx context.Context, frame contract.Inbound) contract.ToolResult {
		return contract.ToolResult{OK: true, Result: json.RawMessage(`{"x":1}`)}
	}
	l, out := newToolTestLoop(device, nil)
	if _, err := l.hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _ = l.onFrame(context.Background(), toolCallFrame("tc_42", "some_tool", 5000))
	result := waitForToolResult(t, out, "tc_42", time.Second)
	if result.Type != contract.TypeToolResult || result.CallID != "tc_42" || !result.OK || string(result.Result) != `{"x":1}` {
		t.Fatalf("result = %+v", result)
	}
}

// A new hello cancels a running call's context and drops its late result.
func TestNewHelloCancelsRunningCallAndDropsItsResult(t *testing.T) {
	entered := make(chan struct{})
	canceled := make(chan struct{})
	device := &toolTestDevice{}
	device.toolCall = func(ctx context.Context, frame contract.Inbound) contract.ToolResult {
		close(entered)
		<-ctx.Done()
		close(canceled)
		return contract.ToolResult{OK: true, Result: json.RawMessage(`{"late":true}`)}
	}
	var mu sync.Mutex
	var logs []string
	logf := func(format string, args ...any) {
		mu.Lock()
		logs = append(logs, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	l, out := newToolTestLoop(device, logf)
	if _, err := l.hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, _ = l.onFrame(context.Background(), toolCallFrame("tc_old", "list_items", 5000))
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("the call never started")
	}
	if _, err := l.hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("the old connection context was not cancelled")
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		joined := strings.Join(logs, "\n")
		mu.Unlock()
		if strings.Contains(joined, "dropped") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case frame := <-out:
		if result, ok := frame.(contract.ToolResult); ok {
			t.Fatalf("a result from the old connection was sent: %+v", result)
		}
	case <-time.After(50 * time.Millisecond):
	}
	mu.Lock()
	joined := strings.Join(logs, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "dropped") {
		t.Fatalf("the dropped result was not logged: %q", joined)
	}
}
