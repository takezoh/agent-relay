// Package t3 is the T3 device: it declares an allowlist of T3 Code's own MCP
// tools as device tools and relays each call to the T3 server's /mcp. It
// declares no Agents. The T3 server runs on the VM's loopback, so the host
// reaches it through `sbx exec` and the VM's relayd (t3-call).
//
// The pure rules are here: which tools are declared, the size limits the
// router applies, and the T3 retry key a caller's request_id becomes.
package t3

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Tool is one T3 MCP tool the device declares. RetryKey names the argument T3
// uses to recognise a repeated request; KeyedAction limits it to one value of
// the tool's `action` argument.
type Tool struct {
	Name        string
	RetryKey    string
	KeyedAction string
}

// Allowed is the device's tool list, in hello order: reads, then the thread
// and workflow operations. Project and schedule management, the tools that
// act only inside a T3 thread, environment settings and attachments are not
// here. A T3 tool not in this list is never declared and its call is
// unknown_tool.
var Allowed = []Tool{
	{Name: "t3_project_list"},
	{Name: "t3_project_read"},
	{Name: "t3_thread_list"},
	{Name: "t3_thread_read"},
	{Name: "t3_thread_search"},
	{Name: "t3_thread_wait"},
	{Name: "t3_thread_launch", RetryKey: "clientRequestId"},
	{Name: "t3_thread_send", RetryKey: "clientRequestId"},
	{Name: "t3_thread_interrupt", RetryKey: "clientRequestId"},
	{Name: "t3_thread_update", RetryKey: "clientRequestId"},
	{Name: "t3_thread_organize"},
	{Name: "t3_pending_request"},
	{Name: "t3_queue"},
	{Name: "t3_workflow", RetryKey: "idempotencyKey", KeyedAction: "start"},
}

// The router's limits on a declared tool list (protocol/README.md "Device
// tools"), measured on compact JSON.
const (
	MaxToolBytes     = 32 * 1024
	MaxTools         = 100
	MaxToolListBytes = 256 * 1024
)

// Declaration is what the device declares from T3's tools/list.
type Declaration struct {
	// Tools are the definitions for hello.tools, in Allowed order.
	Tools []json.RawMessage
	// Names are the declared tool names.
	Names map[string]Tool
	// Skipped says why an allowed tool is not declared.
	Skipped []string
}

// Declare keeps T3's definitions of the allowed tools, as T3 wrote them, in
// Allowed order. A tool T3 does not list or lists twice (the router would drop
// both copies too), one that is too large, and any past the list limits are
// skipped with a reason.
func Declare(listed []json.RawMessage) Declaration {
	byName := map[string]json.RawMessage{}
	twice := map[string]bool{}
	for _, raw := range listed {
		var head struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &head) != nil || head.Name == "" {
			continue
		}
		if _, seen := byName[head.Name]; seen {
			twice[head.Name] = true
		}
		byName[head.Name] = raw
	}
	out := Declaration{Names: map[string]Tool{}}
	total := 0
	for _, tool := range Allowed {
		raw, ok := byName[tool.Name]
		switch {
		case !ok:
			out.Skipped = append(out.Skipped, tool.Name+": T3 does not list it")
			continue
		case twice[tool.Name]:
			out.Skipped = append(out.Skipped, tool.Name+": T3 lists it twice")
			continue
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, raw); err != nil {
			out.Skipped = append(out.Skipped, tool.Name+": not JSON")
			continue
		}
		size := compact.Len()
		switch {
		case size > MaxToolBytes:
			out.Skipped = append(out.Skipped, fmt.Sprintf("%s: %d bytes, over %d", tool.Name, size, MaxToolBytes))
			continue
		case len(out.Tools) >= MaxTools || total+size > MaxToolListBytes:
			out.Skipped = append(out.Skipped, tool.Name+": past the tool list limit")
			continue
		}
		total += size
		out.Tools = append(out.Tools, json.RawMessage(compact.Bytes()))
		out.Names[tool.Name] = tool
	}
	return out
}

// RetryKeyFor is the T3 retry key for a caller's request_id: the same caller
// and request_id always give the same key, so T3 recognises a repeat even
// after the device restarted.
func RetryKeyFor(caller, requestID string) string {
	sum := sha256.Sum256([]byte(caller + "\x00" + requestID))
	return "agent-relay-" + hex.EncodeToString(sum[:16])
}

// WithRetryKey sets the tool's retry key argument from the request_id. Without
// a request_id, for a tool T3 has no key for, or when the caller set the key
// itself, the arguments are returned unchanged. args must be a JSON object.
func WithRetryKey(tool Tool, args json.RawMessage, caller, requestID string) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("arguments must be a JSON object")
	}
	if requestID == "" || tool.RetryKey == "" {
		return args, nil
	}
	if tool.KeyedAction != "" {
		var action string
		if json.Unmarshal(fields["action"], &action) != nil || action != tool.KeyedAction {
			return args, nil
		}
	}
	if _, set := fields[tool.RetryKey]; set {
		return args, nil
	}
	key, _ := json.Marshal(RetryKeyFor(caller, requestID))
	fields[tool.RetryKey] = key
	return json.Marshal(fields)
}
