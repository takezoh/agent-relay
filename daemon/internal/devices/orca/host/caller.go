package host

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// ErrLinkLost means the router socket went away (or was replaced) while a call
// was waiting for its answer. The call may or may not have been applied; the
// operations are safe to repeat (send_message with an idempotency_key,
// acknowledge, reads).
var ErrLinkLost = errors.New("relay: the router connection was lost before the answer arrived")

// DefaultCallTimeout bounds one agent_call.
const DefaultCallTimeout = 30 * time.Second

// Caller runs router operations (`agent_call`) for the daemon's Agents and
// matches each `agent_result` to its call. Both the Local MCP (a bot calling a
// tool) and the hand-over pass (the daemon reading and acknowledging the inbox
// for a bot) use it; the router does not tell them apart.
type Caller struct {
	send    func(frame any) error
	timeout time.Duration
	prefix  string
	seq     atomic.Uint64

	mu      sync.Mutex
	pending map[string]chan contract.Inbound
}

// NewCaller builds a caller that writes frames with send.
func NewCaller(send func(frame any) error, timeout time.Duration) *Caller {
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	var nonce [4]byte
	_, _ = rand.Read(nonce[:])
	return &Caller{
		send:    send,
		timeout: timeout,
		prefix:  "d" + hex.EncodeToString(nonce[:]),
		pending: map[string]chan contract.Inbound{},
	}
}

// Call runs one operation for agentID and returns its result. A refused call is
// a *contract.CallError.
func (c *Caller) Call(ctx context.Context, agentID, op string, args any) (json.RawMessage, error) {
	raw, err := encodeArgs(args)
	if err != nil {
		return nil, err
	}
	callID := fmt.Sprintf("%s_%d", c.prefix, c.seq.Add(1))
	answer := make(chan contract.Inbound, 1)
	c.mu.Lock()
	c.pending[callID] = answer
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, callID)
		c.mu.Unlock()
	}()

	if err := c.send(contract.NewAgentCall(callID, agentID, op, raw)); err != nil {
		return nil, fmt.Errorf("agent_call %s: %w", op, err)
	}
	wait := CallWait(op, raw, c.timeout)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, fmt.Errorf("agent_call %s: no answer within %s", op, wait)
	case frame, ok := <-answer:
		if !ok {
			return nil, ErrLinkLost
		}
		if !frame.OK {
			if frame.Error != nil {
				return nil, frame.Error
			}
			return nil, &contract.CallError{Code: "router_error", Message: "the router refused the call", Status: 500}
		}
		if len(frame.Result) == 0 {
			return json.RawMessage(`{}`), nil
		}
		return frame.Result, nil
	}
}

// Resolve hands an agent_result to the call waiting for it. It reports whether
// a call was waiting.
func (c *Caller) Resolve(frame contract.Inbound) bool {
	c.mu.Lock()
	answer, ok := c.pending[frame.CallID]
	if ok {
		delete(c.pending, frame.CallID)
	}
	c.mu.Unlock()
	if ok {
		answer <- frame
	}
	return ok
}

// FailAll ends every waiting call with ErrLinkLost (the socket was replaced).
func (c *Caller) FailAll() {
	c.mu.Lock()
	pending := c.pending
	c.pending = map[string]chan contract.Inbound{}
	c.mu.Unlock()
	for _, answer := range pending {
		close(answer)
	}
}

func encodeArgs(args any) (json.RawMessage, error) {
	switch v := args.(type) {
	case nil:
		return json.RawMessage(`{}`), nil
	case json.RawMessage:
		if len(v) == 0 {
			return json.RawMessage(`{}`), nil
		}
		return v, nil
	default:
		raw, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("agent_call args: %w", err)
		}
		return raw, nil
	}
}
