package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/device/fake"
	"github.com/takezoh/agent-relay/daemon/internal/devices/t3"
	t3fake "github.com/takezoh/agent-relay/daemon/internal/devices/t3/fake"
	"github.com/takezoh/agent-relay/daemon/internal/host"
)

type t3Rig struct {
	router *fake.Router
	t3     *t3fake.Server

	mu   sync.Mutex
	argv [][]string
}

// startT3 runs the T3 device against the fake router. Its hop runs the VM's
// side in process: t3-call's Serve with a Direct client of the fake T3, as
// `sbx exec -i orca <relayd> t3-call` would inside the VM.
func startT3(t *testing.T) *t3Rig {
	t.Helper()
	var listed []json.RawMessage
	for _, tool := range t3.Allowed {
		listed = append(listed, t3fake.Definition(tool.Name))
	}
	listed = append(listed, t3fake.Definition("t3_project_delete"), t3fake.Definition("t3_mcp_server_update"))
	rig := &t3Rig{router: fake.NewRouter(), t3: t3fake.New("vm-token", listed)}
	t.Cleanup(rig.t3.Close)

	vm := &t3.Direct{Origin: rig.t3.URL, Sessions: &t3.Sessions{
		Path: filepath.Join(t.TempDir(), t3.SessionFileName),
		Issue: func(context.Context) (t3.Session, error) {
			return t3.Session{ID: "s", Token: "vm-token", ExpiresAt: time.Now().Add(time.Hour)}, nil
		},
	}}
	hop := t3.Hop{VM: "orca", Relayd: "/vm/relayd", Run: func(ctx context.Context, bin string, args []string, stdin []byte) ([]byte, error) {
		rig.mu.Lock()
		rig.argv = append(rig.argv, append([]string{bin}, args...))
		rig.mu.Unlock()
		var out bytes.Buffer
		if err := t3.Serve(ctx, vm, bytes.NewReader(stdin), &out); err != nil {
			return nil, err
		}
		return out.Bytes(), nil
	}}
	device, err := t3.New(t3.Options{Port: hop, DeviceName: "T3", Platform: "test/test", DaemonVersion: "test"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- host.Run(ctx, host.Options{
			URL:       "wss://relay.invalid/device/ws",
			Heartbeat: time.Hour,
			BaseDelay: 5 * time.Millisecond,
			MaxDelay:  10 * time.Millisecond,
			Transport: rig.router,
			Device:    device,
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	if !fake.WaitFor(5*time.Second, func() bool { return len(rig.router.Hello().Tools) > 0 }) {
		t.Fatalf("the T3 device never declared its tools: hello = %+v", rig.router.Hello())
	}
	return rig
}

func (r *t3Rig) result(t *testing.T, callID string) contract.ToolResult {
	t.Helper()
	var found contract.ToolResult
	if !fake.WaitFor(10*time.Second, func() bool {
		for _, result := range r.router.ToolResults() {
			if result.CallID == callID {
				found = result
				return true
			}
		}
		return false
	}) {
		t.Fatalf("no tool_result for %s", callID)
	}
	return found
}

func TestT3DeviceDeclaresTheAllowlistAndNoAgents(t *testing.T) {
	rig := startT3(t)
	hello := rig.router.Hello()
	if len(hello.Agents) != 0 || hello.Device.Name != "T3" {
		t.Fatalf("hello = %+v", hello)
	}
	var names []string
	for _, raw := range hello.Tools {
		var head struct{ Name string }
		_ = json.Unmarshal(raw, &head)
		names = append(names, head.Name)
	}
	if len(names) != len(t3.Allowed) || strings.Contains(strings.Join(names, ","), "t3_project_delete") {
		t.Fatalf("declared %v", names)
	}
	rig.mu.Lock()
	argv := strings.Join(rig.argv[0], " ")
	rig.mu.Unlock()
	if argv != "sbx exec -i orca /vm/relayd t3-call" {
		t.Fatalf("hop ran %q", argv)
	}
}

func TestT3DeviceRelaysCallsToT3(t *testing.T) {
	rig := startT3(t)
	rig.router.ToolCall("c-list", "t3_thread_list", "dev/bot", map[string]any{"projectId": "p"}, 0)
	got := rig.result(t, "c-list")
	if !got.OK || !strings.Contains(string(got.Result), `"tool":"t3_thread_list"`) {
		t.Fatalf("t3_thread_list: %+v", got)
	}

	rig.router.ToolCall("c-missing", "t3_thread_read", "dev/bot", map[string]any{"threadId": "missing"}, 0)
	got = rig.result(t, "c-missing")
	if !got.OK || !strings.Contains(string(got.Result), `"isError":true`) {
		t.Fatalf("T3's isError result was not relayed unchanged: %+v", got)
	}

	rig.router.ToolCall("c-invalid", "t3_thread_launch", "dev/bot", map[string]any{}, 0)
	got = rig.result(t, "c-invalid")
	if got.OK || got.Error.Code != "invalid_arguments" {
		t.Fatalf("T3's invalid params: %+v", got)
	}
}

func TestT3DeviceRefusesToolsOutsideTheAllowlist(t *testing.T) {
	rig := startT3(t)
	rig.router.ToolCall("c-delete", "t3_project_delete", "dev/bot", map[string]any{"projectId": "p", "force": true}, 0)
	got := rig.result(t, "c-delete")
	if got.OK || got.Error.Code != "unknown_tool" {
		t.Fatalf("t3_project_delete: %+v", got)
	}
	for _, call := range rig.t3.Calls() {
		if call.Name == "t3_project_delete" {
			t.Fatal("T3 received a tool outside the allowlist")
		}
	}
}

func TestT3DeviceLaunchesOneThreadPerRequestID(t *testing.T) {
	rig := startT3(t)
	args := map[string]any{"title": "probe", "projectId": "p"}
	rig.router.ToolCallWithRequestID("c-1", "t3_thread_launch", "dev/bot", "launch-1", args, 0)
	first := rig.result(t, "c-1")
	rig.router.ToolCallWithRequestID("c-2", "t3_thread_launch", "dev/bot", "launch-1", args, 0)
	second := rig.result(t, "c-2")
	if !first.OK || string(first.Result) != string(second.Result) || rig.t3.Threads() != 1 {
		t.Fatalf("first %+v second %+v threads %d", first, second, rig.t3.Threads())
	}
	if calls := rig.t3.Calls(); len(calls) != 1 || calls[0].Arguments["clientRequestId"] != t3.RetryKeyFor("dev/bot", "launch-1") {
		t.Fatalf("T3 calls %+v", calls)
	}
}

func TestT3DeviceStopsAtTheCallDeadlineAndIsBusyPastFourCalls(t *testing.T) {
	rig := startT3(t)
	rig.t3.Delay(2 * time.Second)
	for i := 1; i <= 5; i++ {
		rig.router.ToolCall(fmt.Sprintf("c-%d", i), "t3_thread_wait", "dev/bot", map[string]any{"threadId": "x"}, 500)
	}
	codes := map[string]int{}
	for i := 1; i <= 5; i++ {
		got := rig.result(t, fmt.Sprintf("c-%d", i))
		if got.OK {
			t.Fatalf("c-%d answered past its deadline: %+v", i, got)
		}
		codes[got.Error.Code]++
	}
	if codes["busy"] != 1 || codes["tool_failed"] != 4 {
		t.Fatalf("codes %v, want 4 tool_failed (deadline) and 1 busy", codes)
	}
}
