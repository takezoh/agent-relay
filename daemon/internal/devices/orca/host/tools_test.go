package host

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// call_device_tool waits for the device's tool as long as the call asked, so the
// daemon waits that long plus a margin: the router's tool_timeout must arrive
// before the daemon gives up. Every other op keeps the usual wait.
func TestCallWaitGivesDeviceToolsTheirTimeoutPlusAMargin(t *testing.T) {
	usual := 30 * time.Second
	cases := []struct {
		op   string
		args string
		want time.Duration
	}{
		{"call_device_tool", `{"device":"d","tool":"t"}`, 35 * time.Second},
		{"call_device_tool", `{"device":"d","tool":"t","timeout_seconds":120}`, 125 * time.Second},
		{"call_device_tool", `{"timeout_seconds":0}`, 35 * time.Second},
		{"call_device_tool", `{"timeout_seconds":"x"}`, 35 * time.Second},
		{"call_device_tool", `not json`, 35 * time.Second},
		{"list_agents", `{"timeout_seconds":120}`, usual},
	}
	for _, c := range cases {
		if got := CallWait(c.op, json.RawMessage(c.args), usual); got != c.want {
			t.Errorf("CallWait(%s, %s) = %s, want %s", c.op, c.args, got, c.want)
		}
	}
}

// The caller applies that wait: a call_device_tool outlives the usual timeout.
func TestCallerWaitsLongerForADeviceTool(t *testing.T) {
	sent := make(chan contract.AgentCall, 2)
	caller := NewCaller(func(frame any) error {
		sent <- frame.(contract.AgentCall)
		return nil
	}, 50*time.Millisecond)

	done := make(chan error, 1)
	go func() {
		_, err := caller.Call(context.Background(), "bot", "call_device_tool", map[string]any{"device": "d", "tool": "t", "timeout_seconds": 1})
		done <- err
	}()
	call := <-sent
	time.Sleep(150 * time.Millisecond)
	caller.Resolve(contract.Inbound{Type: contract.TypeAgentResult, CallID: call.CallID, OK: true, Result: json.RawMessage(`{"result":{}}`)})
	if err := <-done; err != nil {
		t.Fatalf("the tool call must still be waiting after the usual timeout: %v", err)
	}
}

// The daemon declares no tools, so a tool_call (only possible right after a
// declaration change) is answered unknown_tool with the same call_id.
func TestToolCallAnswerSaysTheDaemonHasNoTools(t *testing.T) {
	answer := ToolCallAnswer(contract.Inbound{Type: contract.TypeToolCall, CallID: "tc_1", Tool: "build_status"})
	if answer.Type != contract.TypeToolResult || answer.CallID != "tc_1" || answer.OK || answer.Error == nil ||
		answer.Error.Code != "unknown_tool" || !strings.Contains(answer.Error.Message, "build_status") {
		t.Fatalf("answer = %+v", answer)
	}
}
