// Package fake holds the in-memory stand-ins the relay loop is tested against.
//
// Nothing here talks to a network, a process or a disk: the router and the Orca
// CLI are plain Go values, so the whole cycle (hello, notify, the daemon
// reading and acknowledging the inbox, the Orca send, a bot's tool call) runs
// inside `go test` (see cmd/relayd/local_e2e_test.go).
package fake

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/transport"
)

// Clock is a settable clock.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock starts at t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

// Now implements host.Clock.
func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the clock forward.
func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// Message is one message in the fake router's inbox.
type Message struct {
	Seq     int
	ID      string
	From    string
	To      string
	Subject string
	Body    string
	ReplyTo string
	// ThreadID is the thread's first message; empty means this message.
	ThreadID string
}

// Sent is one send_message a device Agent made.
type Sent struct {
	From string
	Args map[string]any
}

// Router is an in-memory router for one device. It speaks protocol v1 like the
// real MessageRouter: it answers hello with welcome and notifies every declared
// Agent with unread mail (the resync), keeps one inbox per Agent with a read
// position, and runs call operations.
type Router struct {
	mu        sync.Mutex
	toDevice  chan []byte
	conn      *conn
	connected bool
	connects  int

	hello     contract.Hello
	declared  []contract.Agent
	inbox     []Message
	positions map[string]int
	// notified holds the message ids the device said it delivered, as the
	// router's per-message notify receipts do.
	notified map[string]bool
	seq       int
	sent        []Sent
	calls       []contract.Call
	toolResults []contract.ToolResult
	frames      []map[string]any
}

// NewRouter builds a router nobody has connected to yet.
func NewRouter() *Router {
	return &Router{toDevice: make(chan []byte, 256), positions: map[string]int{}, notified: map[string]bool{}}
}

// Connect implements host.TransportPort. Each call is one (re)connection; the
// inbox and the read positions survive it, like the Durable Object's do.
func (r *Router) Connect(context.Context, string, http.Header) (transport.Conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.connected = true
	r.connects++
	r.conn = &conn{r: r, closed: make(chan struct{})}
	return r.conn, nil
}

// Store puts a message in agentID's inbox and notifies the device if it is
// connected, as send_message does on the real router. It returns the id.
func (r *Router) Store(agentID, from, body string) string {
	return r.StoreInThread(agentID, from, body, "")
}

// StoreInThread is Store for a message that continues threadID (the id of the
// thread's first message, as the router keeps it).
func (r *Router) StoreInThread(agentID, from, body, threadID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	id := fmt.Sprintf("msg_%012x", r.seq)
	r.inbox = append(r.inbox, Message{Seq: r.seq, ID: id, From: from, To: "ws:test/" + agentID, Body: body, ThreadID: threadID})
	if r.connected {
		r.pushLocked(map[string]any{"type": contract.TypeNotify, "agent_id": agentID})
	}
	return id
}

// ContinueAfter makes the next stored message's id follow seq, as the real
// router's ids keep growing when a daemon reconnects to it after a restart.
func (r *Router) ContinueAfter(seq int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq = seq
}

// Notify sends a notify frame for agentID (a duplicate or a stray one).
func (r *Router) Notify(agentID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushLocked(map[string]any{"type": contract.TypeNotify, "agent_id": agentID})
}

// Drop closes the current connection, as a network failure would.
func (r *Router) Drop() {
	r.mu.Lock()
	c := r.conn
	r.mu.Unlock()
	if c != nil {
		_ = c.Close(websocket.StatusGoingAway, "dropped")
	}
}

// Unread is agentID's unread messages, oldest first.
func (r *Router) Unread(agentID string) []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.unreadLocked(agentID)
}

// Position is agentID's read position (the highest acknowledged seq).
// Notified reports whether the device told the router it delivered messageID.
func (r *Router) Notified(messageID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.notified[messageID]
}

// Unnotified lists the messages the device has not said it delivered.
func (r *Router) Unnotified(agentID string) []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Message, 0, len(r.inbox))
	for _, msg := range r.unreadLocked(agentID) {
		if !r.notified[msg.ID] {
			out = append(out, msg)
		}
	}
	return out
}

func (r *Router) Position(agentID string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.positions[agentID]
}

// Hello is the last hello frame.
func (r *Router) Hello() contract.Hello {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.hello
}

// Declared is the device's current Agent list (hello or agents_snapshot).
func (r *Router) Declared() []contract.Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]contract.Agent(nil), r.declared...)
}

// SentMessages is every send_message a device Agent made.
func (r *Router) SentMessages() []Sent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Sent(nil), r.sent...)
}

// Calls is every call the device made.
func (r *Router) Calls() []contract.Call {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]contract.Call(nil), r.calls...)
}

// senderJSON is a message's tagged sender, as the router reports it.
func senderJSON(address string) map[string]any {
	if i := strings.LastIndex(address, "/"); i > 0 && i < len(address)-1 {
		return map[string]any{"kind": contract.SenderAgent, "device_id": address[:i], "agent_id": address[i+1:]}
	}
	return map[string]any{"kind": contract.SenderDevice, "device_id": address}
}

// Connects counts the connections (reconnects included).
func (r *Router) Connects() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.connects
}

// RequestRefresh sends agents_refresh to the device.
func (r *Router) RequestRefresh() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pushLocked(map[string]any{"type": contract.TypeAgentsRefresh})
}

// ToolCall pushes a tool_call frame for one device tool. timeoutMS <= 0 uses
// the protocol default of 30 seconds.
func (r *Router) ToolCall(callID, tool, caller string, args map[string]any, timeoutMS int64) {
	r.ToolCallWithRequestID(callID, tool, caller, "", args, timeoutMS)
}

// ToolCallWithRequestID is ToolCall with the caller's request_id (empty sends
// none).
func (r *Router) ToolCallWithRequestID(callID, tool, caller, requestID string, args map[string]any, timeoutMS int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if timeoutMS <= 0 {
		timeoutMS = 30000
	}
	if args == nil {
		args = map[string]any{}
	}
	frame := map[string]any{
		"type": contract.TypeToolCall, "call_id": callID, "tool": tool,
		"arguments": args, "caller": caller, "timeout_ms": timeoutMS,
	}
	if requestID != "" {
		frame["request_id"] = requestID
	}
	r.pushLocked(frame)
}

// ToolResults is every tool_result frame the device sent.
func (r *Router) ToolResults() []contract.ToolResult {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]contract.ToolResult(nil), r.toolResults...)
}

// WaitFor polls cond until it holds or the timeout passes.
func WaitFor(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

func (r *Router) unreadLocked(agentID string) []Message {
	var out []Message
	for _, msg := range r.inbox {
		if msg.To == "ws:test/"+agentID && msg.Seq > r.positions[agentID] {
			out = append(out, msg)
		}
	}
	return out
}

func (r *Router) pushLocked(frame map[string]any) {
	raw, _ := json.Marshal(frame)
	select {
	case r.toDevice <- raw:
	default:
		panic("fake router: the device is not reading")
	}
}

// apply handles one frame the device wrote, like the real router.
func (r *Router) apply(frame map[string]any) {
	r.frames = append(r.frames, frame)
	raw, _ := json.Marshal(frame)
	switch frame["type"] {
	case contract.TypeHello:
		var hello contract.Hello
		_ = json.Unmarshal(raw, &hello)
		r.hello = hello
		if hello.ObservedAt != "" {
			r.declared = hello.Agents
		}
		r.pushLocked(map[string]any{"type": contract.TypeWelcome, "protocol": contract.Version, "device_id": "ws:test", "agents": len(r.declared)})
		for _, agent := range r.declared {
			if len(r.unreadLocked(agent.AgentID)) > 0 {
				r.pushLocked(map[string]any{"type": contract.TypeNotify, "agent_id": agent.AgentID})
			}
		}
	case contract.TypeAgentsSnapshot:
		var snapshot contract.AgentsSnapshot
		_ = json.Unmarshal(raw, &snapshot)
		r.declared = snapshot.Agents
	case contract.TypeCall:
		var call contract.Call
		_ = json.Unmarshal(raw, &call)
		r.calls = append(r.calls, call)
		r.pushLocked(r.run(call))
	case contract.TypeToolResult:
		var result contract.ToolResult
		_ = json.Unmarshal(raw, &result)
		r.toolResults = append(r.toolResults, result)
	}
}

func (r *Router) declaredLocked(agentID string) bool {
	for _, agent := range r.declared {
		if agent.AgentID == agentID {
			return true
		}
	}
	return false
}

func (r *Router) run(call contract.Call) map[string]any {
	failed := func(code string, status int) map[string]any {
		return map[string]any{"type": contract.TypeCallResult, "call_id": call.CallID, "ok": false,
			"error": map[string]any{"code": code, "message": code, "status": status}}
	}
	ok := func(result map[string]any) map[string]any {
		return map[string]any{"type": contract.TypeCallResult, "call_id": call.CallID, "ok": true, "result": result}
	}
	// A device speaks for itself to send; it has no inbox to read.
	if call.Sender.Kind == contract.SenderDevice {
		return failed("agent_only", 403)
	}
	caller := call.Sender.AgentID
	if !r.declaredLocked(caller) {
		return failed("unknown_agent", 403)
	}
	var args map[string]any
	_ = json.Unmarshal(call.Args, &args)
	switch call.Op {
	case "list_messages":
		limit := 20
		if n, isNum := args["limit"].(float64); isNum && n > 0 {
			limit = int(n)
		}
		unread := r.unreadLocked(caller)
		if args["unnotified_only"] == true {
			waiting := make([]Message, 0, len(unread))
			for _, msg := range unread {
				if !r.notified[msg.ID] {
					waiting = append(waiting, msg)
				}
			}
			unread = waiting
		}
		if len(unread) > limit {
			unread = unread[:limit]
		}
		out := make([]map[string]any, 0, len(unread))
		for _, msg := range unread {
			thread := msg.ThreadID
			if thread == "" {
				thread = msg.ID
			}
			out = append(out, map[string]any{
				"message_id": msg.ID, "from": senderJSON(msg.From), "to": msg.To, "subject": msg.Subject, "body": msg.Body,
				"reply_to": nil, "thread_id": thread, "state": "delivered",
				"created_at": "2026-12-06T12:00:00.000Z",
			})
		}
		return ok(map[string]any{"messages": out, "next_cursor": nil})
	case "mark_notified":
		id, _ := args["message_id"].(string)
		for _, msg := range r.inbox {
			if msg.ID == id && msg.To == "ws:test/"+caller {
				r.notified[id] = true
				return ok(map[string]any{"message_id": id, "state": "notified"})
			}
		}
		return failed("message_not_found", 404)
	case "acknowledge":
		id, _ := args["message_id"].(string)
		for _, msg := range r.inbox {
			if msg.ID == id && msg.To == "ws:test/"+caller {
				if msg.Seq > r.positions[caller] {
					r.positions[caller] = msg.Seq
				}
				return ok(map[string]any{"message_id": id, "read": true})
			}
		}
		return failed("message_not_found", 404)
	case "send_message":
		r.sent = append(r.sent, Sent{From: caller, Args: args})
		r.seq++
		return ok(map[string]any{"message": map[string]any{"message_id": fmt.Sprintf("msg_%012x", r.seq), "state": "delivered"}, "idempotent_replay": false})
	case "list_agents":
		agents := make([]map[string]any, 0, len(r.declared))
		for _, agent := range r.declared {
			agents = append(agents, map[string]any{"agent": "ws:test/" + agent.AgentID, "agent_id": agent.AgentID, "name": agent.Name})
		}
		return ok(map[string]any{"agents": agents})
	default:
		return failed("unknown_op", 400)
	}
}

// conn is the device's end of the in-memory socket.
type conn struct {
	r      *Router
	closed chan struct{}
	once   sync.Once
}

func (c *conn) Read(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, fmt.Errorf("fake router: closed")
	case raw := <-c.r.toDevice:
		return raw, nil
	}
}

func (c *conn) Write(_ context.Context, data []byte) error {
	select {
	case <-c.closed:
		return fmt.Errorf("fake router: closed")
	default:
	}
	var frame map[string]any
	if err := json.Unmarshal(data, &frame); err != nil {
		return fmt.Errorf("fake router: frame is not JSON: %w", err)
	}
	c.r.mu.Lock()
	defer c.r.mu.Unlock()
	c.r.apply(frame)
	return nil
}

func (c *conn) Ping(context.Context) error { return nil }

func (c *conn) Close(websocket.StatusCode, string) error {
	c.once.Do(func() {
		close(c.closed)
		c.r.mu.Lock()
		if c.r.conn == c {
			c.r.connected = false
		}
		// Frames queued for the old socket are lost with it.
		for {
			select {
			case <-c.r.toDevice:
				continue
			default:
			}
			break
		}
		c.r.mu.Unlock()
	})
	return nil
}
