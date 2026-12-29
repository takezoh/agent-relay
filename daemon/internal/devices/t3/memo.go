package t3

import (
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
)

// MemoTTL is how long a result is kept for a repeat of the same request
// (protocol/README.md "Unknown outcomes": a device with side effects answers a
// repeat by (caller, request_id) for 10 minutes).
const MemoTTL = 10 * time.Minute

type memoKey struct {
	caller    string
	requestID string
}

type memoEntry struct {
	done    bool
	result  contract.ToolResult
	expires time.Time
}

// memo remembers the answers T3 gave, by (caller, request_id). A call whose
// key is still running is answered busy; a failure that never reached an
// answer from T3 (the hop or the session failed) is forgotten, so the caller's
// retry runs again. Entries live MemoTTL; with four calls at a time and each
// taking at least one round trip to T3, that bounds the map.
type memo struct {
	now func() time.Time

	mu      sync.Mutex
	entries map[memoKey]*memoEntry
}

func newMemo(now func() time.Time) *memo {
	if now == nil {
		now = time.Now
	}
	return &memo{now: now, entries: map[memoKey]*memoEntry{}}
}

// begin returns the remembered answer for key (found true), or claims the key
// for a new call (found false, running false). running is true when another
// call with the key has not finished.
func (m *memo) begin(key memoKey) (result contract.ToolResult, found, running bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for k, e := range m.entries {
		if e.done && !now.Before(e.expires) {
			delete(m.entries, k)
		}
	}
	if e, ok := m.entries[key]; ok {
		if !e.done {
			return contract.ToolResult{}, false, true
		}
		return e.result, true, false
	}
	m.entries[key] = &memoEntry{}
	return contract.ToolResult{}, false, false
}

// finish records the answer of a claimed key, or forgets the key when the
// answer is not T3's (keep false).
func (m *memo) finish(key memoKey, result contract.ToolResult, keep bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !keep {
		delete(m.entries, key)
		return
	}
	m.entries[key] = &memoEntry{done: true, result: result, expires: m.now().Add(MemoTTL)}
}
