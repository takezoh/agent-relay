package t3

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// stubPort is a Port whose answers the test sets.
type stubPort struct {
	mu      sync.Mutex
	tools   []json.RawMessage
	listErr error
	calls   []string
	answer  func(name string, args json.RawMessage) (json.RawMessage, error)
	block   chan struct{}
}

func (p *stubPort) ListTools(context.Context) ([]json.RawMessage, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tools, p.listErr
}

func (p *stubPort) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	p.mu.Lock()
	p.calls = append(p.calls, name+" "+string(args))
	answer, block := p.answer, p.block
	p.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if answer != nil {
		return answer(name, args)
	}
	return json.RawMessage(`{"content":[],"isError":false}`), nil
}

func (p *stubPort) callCount() int { p.mu.Lock(); defer p.mu.Unlock(); return len(p.calls) }

func newDevice(t *testing.T, port *stubPort) *Device {
	t.Helper()
	if port.tools == nil {
		for _, name := range allowedNames() {
			port.tools = append(port.tools, definition(name, 0))
		}
		port.tools = append(port.tools, definition("t3_project_delete", 0))
	}
	d, err := New(Options{Port: port, DeviceName: "T3", Platform: "test", DaemonVersion: "0"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d
}

func toolCall(tool, args, requestID string) contract.Inbound {
	return contract.Inbound{Type: contract.TypeToolCall, CallID: "c1", Tool: tool, Arguments: json.RawMessage(args), Caller: "dev/bot", RequestID: requestID, TimeoutMS: 30000}
}

func TestHelloDeclaresTheAllowlistAndNoAgents(t *testing.T) {
	port := &stubPort{}
	d := newDevice(t, port)
	hello, err := d.Hello(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hello.Agents) != 0 || hello.ObservedAt == "" {
		t.Fatalf("agents %v observed_at %q", hello.Agents, hello.ObservedAt)
	}
	if len(hello.Tools) != len(Allowed) {
		t.Fatalf("declared %d tools", len(hello.Tools))
	}
	raw, _ := json.Marshal(hello)
	if strings.Contains(string(raw), "t3_project_delete") {
		t.Fatal("hello declares a tool outside the allowlist")
	}
	snapshot, ok := d.Refresh(context.Background()).(contract.AgentsSnapshot)
	if !ok || len(snapshot.Agents) != 0 {
		t.Fatalf("refresh = %#v", d.Refresh(context.Background()))
	}
}

func TestHelloKeepsTheLastListWhenT3CannotBeRead(t *testing.T) {
	port := &stubPort{}
	d := newDevice(t, port)
	port.mu.Lock()
	port.listErr = errors.New("sbx exec failed")
	port.mu.Unlock()
	hello, err := d.Hello(context.Background())
	if err != nil || len(hello.Tools) != len(Allowed) {
		t.Fatalf("hello %d tools, %v", len(hello.Tools), err)
	}

	fresh, _ := New(Options{Port: &stubPort{listErr: errors.New("down")}})
	if _, err := fresh.Hello(context.Background()); err == nil {
		t.Fatal("a hello with no list ever read succeeded")
	}
}

func TestToolCallRefusesUndeclaredTools(t *testing.T) {
	port := &stubPort{}
	d := newDevice(t, port)
	got := d.ToolCall(context.Background(), toolCall("t3_project_delete", `{"projectId":"p","force":true}`, ""))
	if got.OK || got.Error == nil || got.Error.Code != "unknown_tool" || port.callCount() != 0 {
		t.Fatalf("result %+v, T3 calls %d", got, port.callCount())
	}
}

func TestToolCallRelaysTheResultUnchanged(t *testing.T) {
	port := &stubPort{answer: func(string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"content":[{"type":"text","text":"no"}],"isError":true}`), nil
	}}
	d := newDevice(t, port)
	got := d.ToolCall(context.Background(), toolCall("t3_thread_read", `{"threadId":"x"}`, ""))
	if !got.OK || got.CallID != "c1" || string(got.Result) != `{"content":[{"type":"text","text":"no"}],"isError":true}` {
		t.Fatalf("result %+v", got)
	}
}

func TestToolCallMapsT3Refusals(t *testing.T) {
	cases := []struct {
		err  error
		code string
	}{
		{&RPCError{Code: rpcInvalidParams, Message: "title is required"}, "invalid_arguments"},
		{&RPCError{Code: -32000, Message: "capability_denied"}, "tool_failed"},
		{errors.New("sbx exec: exit 1"), "tool_failed"},
	}
	for _, c := range cases {
		port := &stubPort{answer: func(string, json.RawMessage) (json.RawMessage, error) { return nil, c.err }}
		d := newDevice(t, port)
		got := d.ToolCall(context.Background(), toolCall("t3_thread_launch", `{}`, ""))
		if got.OK || got.Error.Code != c.code {
			t.Fatalf("%v: %+v", c.err, got.Error)
		}
	}
	d := newDevice(t, &stubPort{})
	if got := d.ToolCall(context.Background(), toolCall("t3_thread_list", `[1]`, "")); got.Error == nil || got.Error.Code != "invalid_arguments" {
		t.Fatalf("array arguments: %+v", got)
	}
}

func TestToolCallAnswersARepeatedRequestOnce(t *testing.T) {
	port := &stubPort{}
	d := newDevice(t, port)
	first := d.ToolCall(context.Background(), toolCall("t3_thread_launch", `{"title":"t"}`, "r1"))
	repeat := toolCall("t3_thread_launch", `{"title":"t"}`, "r1")
	repeat.CallID = "c2"
	second := d.ToolCall(context.Background(), repeat)
	if !first.OK || !second.OK || second.CallID != "c2" || string(first.Result) != string(second.Result) {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if port.callCount() != 1 {
		t.Fatalf("T3 called %d times", port.callCount())
	}
	if !strings.Contains(port.calls[0], RetryKeyFor("dev/bot", "r1")) {
		t.Fatalf("T3 got no retry key: %s", port.calls[0])
	}
	other := toolCall("t3_thread_launch", `{"title":"t"}`, "r1")
	other.Caller = "dev/other"
	d.ToolCall(context.Background(), other)
	if port.callCount() != 2 {
		t.Fatal("another caller's request_id was answered from memory")
	}
}

func TestToolCallForgetsAFailureToReachT3(t *testing.T) {
	failing := true
	port := &stubPort{answer: func(string, json.RawMessage) (json.RawMessage, error) {
		if failing {
			return nil, errors.New("sbx exec: exit 1")
		}
		return json.RawMessage(`{"content":[]}`), nil
	}}
	d := newDevice(t, port)
	if got := d.ToolCall(context.Background(), toolCall("t3_thread_send", `{"threadId":"x","message":"m"}`, "r1")); got.OK {
		t.Fatal("the failing call succeeded")
	}
	failing = false
	if got := d.ToolCall(context.Background(), toolCall("t3_thread_send", `{"threadId":"x","message":"m"}`, "r1")); !got.OK {
		t.Fatalf("retry after a failure: %+v", got)
	}
	if port.callCount() != 2 {
		t.Fatalf("T3 called %d times", port.callCount())
	}
}

func TestToolCallIsBusyWhileTheSameRequestRuns(t *testing.T) {
	port := &stubPort{block: make(chan struct{})}
	d := newDevice(t, port)
	done := make(chan contract.ToolResult)
	go func() { done <- d.ToolCall(context.Background(), toolCall("t3_thread_launch", `{"title":"t"}`, "r1")) }()
	deadline := time.Now().Add(2 * time.Second)
	for port.callCount() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	busy := d.ToolCall(context.Background(), toolCall("t3_thread_launch", `{"title":"t"}`, "r1"))
	if busy.Error == nil || busy.Error.Code != "busy" {
		t.Fatalf("repeat while running: %+v", busy)
	}
	close(port.block)
	if first := <-done; !first.OK {
		t.Fatalf("first call: %+v", first)
	}
}

func TestMemoForgetsAnswersAfterTheirTTL(t *testing.T) {
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	m := newMemo(func() time.Time { return clock })
	key := memoKey{caller: "dev/bot", requestID: "r1"}
	m.begin(key)
	m.finish(key, contract.ToolResult{OK: true}, true)
	clock = clock.Add(MemoTTL - time.Second)
	if _, found, _ := m.begin(key); !found {
		t.Fatal("answer forgotten before its TTL")
	}
	clock = clock.Add(time.Second)
	if _, found, running := m.begin(key); found || running {
		t.Fatal("answer kept past its TTL")
	}
}
