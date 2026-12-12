package host

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// Device tools (protocol/README.md "Device tools"). The router bounds a
// call_device_tool by its timeout_seconds (default 30, at most 120); the
// daemon's Local MCP waits that long plus a margin, so the router's answer
// (the result, or tool_timeout) always arrives before the daemon gives up.
const (
	defaultToolTimeout = 30 * time.Second
	maxToolTimeout     = 120 * time.Second
	toolCallMargin     = 5 * time.Second
)

// CallWait is how long one agent_call waits for its agent_result.
func CallWait(op string, args json.RawMessage, usual time.Duration) time.Duration {
	if op != "call_device_tool" {
		return usual
	}
	var parsed struct {
		TimeoutSeconds *float64 `json:"timeout_seconds"`
	}
	timeout := defaultToolTimeout
	if json.Unmarshal(args, &parsed) == nil && parsed.TimeoutSeconds != nil {
		seconds := *parsed.TimeoutSeconds
		if seconds == float64(int64(seconds)) && seconds >= 1 && time.Duration(seconds)*time.Second <= maxToolTimeout {
			timeout = time.Duration(seconds) * time.Second
		}
	}
	return timeout + toolCallMargin
}

// ToolCallAnswer answers a tool_call. The daemon declares no tools, so the
// router does not send one; if it does (right after a declaration changed),
// the answer is unknown_tool.
func ToolCallAnswer(frame contract.Inbound) contract.ToolResult {
	return contract.NewToolResultError(frame.CallID, "unknown_tool", fmt.Sprintf("This device declares no tool named %s.", frame.Tool))
}
