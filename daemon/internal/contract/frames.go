// Package contract holds the Go types for the protocol v1 frames exchanged with the
// router (protocol/schema). It encodes and decodes only; the contract lives in
// `protocol/` at the repository root.
//
//	Hello                <-> schema/hello.json                  (device -> router)
//	AgentsSnapshot       <-> schema/agents_snapshot.json        (device -> router)
//	AgentsRefreshFailed  <-> schema/agents_refresh_failed.json  (device -> router)
//	Call                 <-> schema/call.json                   (device -> router)
//	ToolsSnapshot        <-> schema/tools_snapshot.json         (device -> router)
//	ToolResult           <-> schema/tool_result.json            (device -> router)
//	Ping                 <-> schema/ping.json                   (device -> router)
//	Inbound is the union of the router -> device frames:
//	  schema/{welcome,notify,agents_refresh,call_result,tool_call,pong,error}.json
//
// The router is the authority for messages and read state; this package never
// decides anything.
package contract

import (
	"encoding/json"
	"fmt"
)

// Version is the protocol revision advertised in hello. Its source of truth is
// the protocol/version file (TestVersionMatchesTheContract).
const Version = 1

// Frame types.
const (
	TypeHello               = "hello"
	TypeWelcome             = "welcome"
	TypeAgentsSnapshot      = "agents_snapshot"
	TypeAgentsRefresh       = "agents_refresh"
	TypeAgentsRefreshFailed = "agents_refresh_failed"
	TypeCall                = "call"
	TypeCallResult          = "call_result"
	TypeNotify              = "notify"
	TypeToolsSnapshot       = "tools_snapshot"
	TypeToolCall            = "tool_call"
	TypeToolResult          = "tool_result"
	TypePing                = "ping"
	TypePong                = "pong"
	TypeError               = "error"
)

// Device describes the connecting device. The router derives the device id
// from the verified credential, never from this label.
type Device struct {
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Version  string `json:"version"`
}

// Agent is one Agent the device declares. For the daemon it is one Orca bot:
// AgentID is the bot UUID.
type Agent struct {
	AgentID     string `json:"agent_id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Paused      bool   `json:"paused,omitempty"`
}

// Hello is sent once per connection, immediately after the socket opens. An
// empty ObservedAt claims no observation: the router keeps the Agent list it
// has, so a failed bot list does not replace a good list with an empty one.
//
// Tools are the device's tool definitions, kept as the device wrote them (the
// router checks only name, inputSchema and size). A hello without tools
// declares none.
type Hello struct {
	Type       string            `json:"type"`
	Protocol   int               `json:"protocol"`
	ObservedAt string            `json:"observed_at,omitempty"`
	Device     Device            `json:"device"`
	Agents     []Agent           `json:"agents"`
	Tools      []json.RawMessage `json:"tools,omitempty"`
}

// NewHello builds a hello frame with the current protocol version. Nil or
// empty tools leave the tools field out of the JSON.
func NewHello(device Device, agents []Agent, observedAt string, tools []json.RawMessage) Hello {
	if agents == nil {
		agents = []Agent{}
	}
	return Hello{Type: TypeHello, Protocol: Version, ObservedAt: observedAt, Device: device, Agents: agents, Tools: tools}
}

// AgentsSnapshot replaces the device's Agent list: the answer to
// agents_refresh, or unsolicited when the Agents change.
type AgentsSnapshot struct {
	Type       string  `json:"type"`
	ObservedAt string  `json:"observed_at"`
	Agents     []Agent `json:"agents"`
}

// NewAgentsSnapshot builds the snapshot frame.
func NewAgentsSnapshot(agents []Agent, observedAt string) AgentsSnapshot {
	if agents == nil {
		agents = []Agent{}
	}
	return AgentsSnapshot{Type: TypeAgentsSnapshot, ObservedAt: observedAt, Agents: agents}
}

// AgentsRefreshFailed reports that the device could not read its Agents. The
// router keeps the list it has and marks it stale.
type AgentsRefreshFailed struct {
	Type   string `json:"type"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
}

// NewAgentsRefreshFailed builds the failure frame (`bot_list_failed`, `cli_timeout`).
func NewAgentsRefreshFailed(code, reason string) AgentsRefreshFailed {
	return AgentsRefreshFailed{Type: TypeAgentsRefreshFailed, Code: code, Reason: reason}
}

// CallSender is who is calling on a device socket. The device id is never here:
// it comes from the verified credential. Kind is the tag, so a caller that is
// not an Agent is never inferred from a missing AgentID alone.
type CallSender struct {
	Kind    string `json:"kind"`
	AgentID string `json:"agent_id,omitempty"`
}

// The two sender kinds.
const (
	SenderAgent  = "agent"
	SenderDevice = "device"
)

// AgentSender is the sender of one of the device's declared Agents.
func AgentSender(agentID string) CallSender { return CallSender{Kind: SenderAgent, AgentID: agentID} }

// DeviceSender is the sender of the device itself.
func DeviceSender() CallSender { return CallSender{Kind: SenderDevice} }

// Call is one operation for one declared Agent, or for the device itself. Op is
// a tool name from protocol/tools.json and Args its arguments.
type Call struct {
	Type   string          `json:"type"`
	CallID string          `json:"call_id"`
	Sender CallSender      `json:"sender"`
	Op     string          `json:"op"`
	Args   json.RawMessage `json:"args"`
}

// NewCall builds a call by one of the device's Agents; nil args become `{}`.
func NewCall(callID, agentID, op string, args json.RawMessage) Call {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	return Call{Type: TypeCall, CallID: callID, Sender: AgentSender(agentID), Op: op, Args: args}
}

// NewDeviceCall builds a call by the device itself; nil args become `{}`.
func NewDeviceCall(callID, op string, args json.RawMessage) Call {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	return Call{Type: TypeCall, CallID: callID, Sender: DeviceSender(), Op: op, Args: args}
}

// ToolsSnapshot replaces the device's tool list after hello.
type ToolsSnapshot struct {
	Type  string            `json:"type"`
	Tools []json.RawMessage `json:"tools"`
}

// ToolError is a failed tool_result: unknown_tool, invalid_arguments,
// forbidden or busy (other codes reach the caller as tool_failed).
type ToolError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ToolResult answers one tool_call, once, with the same call_id.
type ToolResult struct {
	Type   string          `json:"type"`
	CallID string          `json:"call_id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *ToolError      `json:"error,omitempty"`
}

// NewToolResultError builds a refused tool_result.
func NewToolResultError(callID, code, message string) ToolResult {
	return ToolResult{Type: TypeToolResult, CallID: callID, Error: &ToolError{Code: code, Message: message}}
}

// Ping is the application-level liveness frame (the daemon uses WebSocket
// control pings instead; it is here for completeness of the contract).
type Ping struct {
	Type string `json:"type"`
}

// CallError is a failed call_result: a stable code, a message for humans and
// the HTTP-like status the tool reports.
type CallError struct {
	MissingChunks []int  `json:"missing_chunks,omitempty"`
	Code          string `json:"code"`
	Message       string `json:"message"`
	Status        int    `json:"status"`
}

func (e *CallError) Error() string {
	return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message)
}

// Inbound is the union of the frames the router sends. Unknown types keep an
// empty payload; the caller decides what to do with them.
type Inbound struct {
	Type string `json:"type"`
	// welcome
	Protocol int    `json:"protocol,omitempty"`
	DeviceID string `json:"device_id,omitempty"`
	Agents   int    `json:"agents,omitempty"`
	// notify
	AgentID string `json:"agent_id,omitempty"`
	// call_result (and tool_call's call_id)
	CallID string          `json:"call_id,omitempty"`
	OK     bool            `json:"ok,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *CallError      `json:"error,omitempty"`
	// tool_call
	Tool      string          `json:"tool,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	Caller    string          `json:"caller,omitempty"`
	TimeoutMS int64           `json:"timeout_ms,omitempty"`
	RequestID string          `json:"request_id,omitempty"`
	// error
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// InboxMessage is one message as list_messages and get_message return it.
type Attachment struct {
	ID   string `json:"transfer_id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}
type InboxMessage struct {
	Attachments []Attachment `json:"attachments,omitempty"`
	MessageID   string       `json:"message_id"`
	From        MessageFrom  `json:"from"`
	To          string       `json:"to"`
	Subject     string       `json:"subject"`
	Body        string       `json:"body"`
	ReplyTo     string       `json:"reply_to"`
	ThreadID    string       `json:"thread_id"`
	State       string       `json:"state"`
	CreatedAt   string       `json:"created_at"`
}

// MessageFrom is the sender of a message: an Agent on a device, or the device
// itself. Kind is the tag; AgentID is set only when Kind is "agent". A device has
// no inbox, so a message from one has no reply target.
type MessageFrom struct {
	Kind     string `json:"kind"`
	DeviceID string `json:"device_id"`
	AgentID  string `json:"agent_id,omitempty"`
}

// Address is "<device_id>/<agent_id>" for an Agent, or the device id for the
// device itself, for the mail header. It is never parsed back.
func (m MessageFrom) Address() string {
	if m.Kind == SenderDevice || m.AgentID == "" {
		return m.DeviceID
	}
	return m.DeviceID + "/" + m.AgentID
}

// CanReceive reports whether an answer can reach the sender: only an Agent has
// an inbox.
func (m MessageFrom) CanReceive() bool { return m.Kind == SenderAgent && m.AgentID != "" }

// MessagePage is the list_messages result.
type MessagePage struct {
	Messages   []InboxMessage `json:"messages"`
	NextCursor *string        `json:"next_cursor"`
}
