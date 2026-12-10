// Package wire holds the Go types for the protocol v2 frames exchanged with the
// router (protocol/schema). It encodes and decodes only; the contract lives in
// `protocol/` at the repository root.
//
//	Hello                <-> schema/hello.json                  (device -> router)
//	AgentsSnapshot       <-> schema/agents_snapshot.json        (device -> router)
//	AgentsRefreshFailed  <-> schema/agents_refresh_failed.json  (device -> router)
//	AgentCall            <-> schema/agent_call.json             (device -> router)
//	Ping                 <-> schema/ping.json                   (device -> router)
//	Inbound is the union of the router -> device frames:
//	  schema/{welcome,notify,agents_refresh,agent_result,pong,error}.json
//
// The router is the authority for messages and read state; this package never
// decides anything.
package wire

import (
	"encoding/json"
	"fmt"
)

// Version is the protocol revision advertised in hello. Its source of truth is
// the protocol/version file (TestVersionMatchesTheContract).
const Version = 2

// Frame types.
const (
	TypeHello               = "hello"
	TypeWelcome             = "welcome"
	TypeAgentsSnapshot      = "agents_snapshot"
	TypeAgentsRefresh       = "agents_refresh"
	TypeAgentsRefreshFailed = "agents_refresh_failed"
	TypeAgentCall           = "agent_call"
	TypeAgentResult         = "agent_result"
	TypeNotify              = "notify"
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
type Hello struct {
	Type       string  `json:"type"`
	Protocol   int     `json:"protocol"`
	ObservedAt string  `json:"observed_at,omitempty"`
	Device     Device  `json:"device"`
	Agents     []Agent `json:"agents"`
}

// NewHello builds a hello frame with the current protocol version.
func NewHello(device Device, agents []Agent, observedAt string) Hello {
	if agents == nil {
		agents = []Agent{}
	}
	return Hello{Type: TypeHello, Protocol: Version, ObservedAt: observedAt, Device: device, Agents: agents}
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

// AgentCall is one operation for one declared Agent. Op is a tool name from
// protocol/tools.json and Args its arguments.
type AgentCall struct {
	Type    string          `json:"type"`
	CallID  string          `json:"call_id"`
	AgentID string          `json:"agent_id"`
	Op      string          `json:"op"`
	Args    json.RawMessage `json:"args"`
}

// NewAgentCall builds a call; nil args become `{}`.
func NewAgentCall(callID, agentID, op string, args json.RawMessage) AgentCall {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	return AgentCall{Type: TypeAgentCall, CallID: callID, AgentID: agentID, Op: op, Args: args}
}

// Ping is the application-level liveness frame (the daemon uses WebSocket
// control pings instead; it is here for completeness of the contract).
type Ping struct {
	Type string `json:"type"`
}

// CallError is a failed agent_result: a stable code, a message for humans and
// the HTTP-like status the tool reports.
type CallError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"status"`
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
	// agent_result
	CallID string          `json:"call_id,omitempty"`
	OK     bool            `json:"ok,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *CallError      `json:"error,omitempty"`
	// error
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
}

// InboxMessage is one message as list_messages and get_message return it.
type InboxMessage struct {
	MessageID string `json:"message_id"`
	From      string `json:"from"`
	To        string `json:"to"`
	Subject   string `json:"subject"`
	Body      string `json:"body"`
	Kind      string `json:"kind"`
	ReplyTo   string `json:"reply_to"`
	ThreadID  string `json:"thread_id"`
	State     string `json:"state"`
	Read      bool   `json:"read"`
	CreatedAt string `json:"created_at"`
}

// MessagePage is the list_messages result.
type MessagePage struct {
	Messages   []InboxMessage `json:"messages"`
	NextCursor *string        `json:"next_cursor"`
}
