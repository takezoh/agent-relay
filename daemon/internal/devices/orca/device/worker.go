package device

import (
	"context"
	"sync"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/handoff"
)

// worker runs hand-over passes, one at a time, in the order the Agents were
// notified. It never runs inside the socket's read loop: a pass waits for
// agent_result frames, which only the read loop can deliver.
type worker struct {
	queue *handoff.Queue
	inbox handoff.Inbox
	hand  handoff.Handover
	logf  func(string, ...any)

	mu     sync.Mutex
	order  []string
	signal chan struct{}
}

func newWorker(inbox handoff.Inbox, hand handoff.Handover, logf func(string, ...any)) *worker {
	return &worker{
		queue:  handoff.NewQueue(),
		inbox:  inbox,
		hand:   hand,
		logf:   logf,
		signal: make(chan struct{}, 1),
	}
}

// Notify records that the Agent has unread messages. It never blocks.
func (w *worker) Notify(agentID string) {
	if !w.queue.Notify(agentID) {
		return
	}
	w.mu.Lock()
	w.order = append(w.order, agentID)
	w.mu.Unlock()
	select {
	case w.signal <- struct{}{}:
	default:
	}
}

func (w *worker) next() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.order) == 0 {
		return "", false
	}
	agentID := w.order[0]
	w.order = w.order[1:]
	return agentID, true
}

// run serves passes until ctx ends. A failed pass is logged and left: the
// Agent's read position stays before the message that failed, and the next
// notify or reconnect (the router notifies again after every hello) retries.
func (w *worker) run(ctx context.Context) {
	for {
		agentID, ok := w.next()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-w.signal:
				continue
			}
		}
		for {
			handed, err := handoff.Pass(ctx, agentID, w.inbox, w.hand)
			if handed > 0 {
				w.logf("handed %d message(s) to %s", handed, agentID)
			}
			if err != nil && ctx.Err() == nil {
				w.logf("hand-over for %s stopped (the next notify or reconnect retries): %v", agentID, err)
			}
			if !w.queue.Finished(agentID) {
				break
			}
		}
		if ctx.Err() != nil {
			return
		}
	}
}
