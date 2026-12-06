package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// DefaultStoreLimit bounds the local outbox. Records are small (a message body
// plus its replies) and old ones are only needed for reply correlation while
// the Worker's TTL is running, so a few thousand is plenty.
const DefaultStoreLimit = 2000

// Store is the outbox: the daemon's durable record of what it sent.
type Store interface {
	// Get returns a copy of the record for messageID.
	Get(messageID string) (*Record, bool)
	// FindByReplyTo matches anything a bot may use as reply_to: the Worker's
	// message id, the Worker's idempotency key, or Orca's message id.
	FindByReplyTo(token string) (*Record, bool)
	// Put stores (or replaces) a record.
	Put(rec *Record) error
	// List returns copies of all records, oldest first.
	List() []*Record
	// Len is the number of stored records.
	Len() int
}

// MemoryStore is an in-memory outbox. It is also the body of FileStore, so the
// state machine is tested against the same code that runs on disk.
type MemoryStore struct {
	mu    sync.Mutex
	limit int
	order []string
	byID  map[string]*Record
}

// NewMemoryStore builds a bounded in-memory outbox.
func NewMemoryStore(limit int) *MemoryStore {
	if limit <= 0 {
		limit = DefaultStoreLimit
	}
	return &MemoryStore{limit: limit, byID: map[string]*Record{}}
}

// Get implements Store.
func (s *MemoryStore) Get(messageID string) (*Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[messageID]
	if !ok {
		return nil, false
	}
	return rec.Clone(), true
}

// FindByReplyTo implements Store.
func (s *MemoryStore) FindByReplyTo(token string) (*Record, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.byID {
		if rec.MessageID == token || rec.RequestID == token || rec.IdempotencyKey == token {
			return rec.Clone(), true
		}
	}
	return nil, false
}

// Put implements Store.
func (s *MemoryStore) Put(rec *Record) error {
	if rec == nil || rec.MessageID == "" {
		return fmt.Errorf("record needs a message_id")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.byID[rec.MessageID]; !exists {
		s.order = append(s.order, rec.MessageID)
	}
	s.byID[rec.MessageID] = rec.Clone()
	s.evictLocked()
	return nil
}

// List implements Store.
func (s *MemoryStore) List() []*Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*Record, 0, len(s.order))
	for _, id := range s.order {
		if rec, ok := s.byID[id]; ok {
			out = append(out, rec.Clone())
		}
	}
	return out
}

// Len implements Store.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byID)
}

// evictLocked drops the oldest settled records once the limit is exceeded.
func (s *MemoryStore) evictLocked() {
	for len(s.order) > s.limit {
		victim := -1
		for i, id := range s.order {
			rec, ok := s.byID[id]
			if !ok {
				victim = i
				break
			}
			if rec.State == StateReplyReceived || rec.State == StateUnknown || rec.State == StateFailed {
				victim = i
				break
			}
		}
		if victim < 0 {
			victim = 0
		}
		delete(s.byID, s.order[victim])
		s.order = append(s.order[:victim], s.order[victim+1:]...)
	}
}

// FileStore is the outbox on disk: state that survives a daemon restart, so a
// redelivered frame cannot become a second Orca message.
type FileStore struct {
	mu    sync.Mutex
	path  string
	inner *MemoryStore
}

type storeDocument struct {
	Version int       `json:"version"`
	Records []*Record `json:"records"`
}

// NewFileStore opens (or creates) the outbox at path.
func NewFileStore(path string, limit int) (*FileStore, error) {
	if path == "" {
		return nil, fmt.Errorf("outbox path is empty")
	}
	fs := &FileStore{path: path, inner: NewMemoryStore(limit)}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return fs, nil
		}
		return nil, fmt.Errorf("outbox %s: %w", path, err)
	}
	if len(raw) == 0 {
		return fs, nil
	}
	var doc storeDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("outbox %s: %w", path, err)
	}
	for _, rec := range doc.Records {
		if rec == nil || rec.MessageID == "" {
			continue
		}
		if err := fs.inner.Put(rec); err != nil {
			return nil, fmt.Errorf("outbox %s: %w", path, err)
		}
	}
	return fs, nil
}

// Get implements Store.
func (f *FileStore) Get(messageID string) (*Record, bool) { return f.inner.Get(messageID) }

// FindByReplyTo implements Store.
func (f *FileStore) FindByReplyTo(token string) (*Record, bool) {
	return f.inner.FindByReplyTo(token)
}

// Put implements Store and writes the whole outbox atomically.
func (f *FileStore) Put(rec *Record) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.inner.Put(rec); err != nil {
		return err
	}
	return f.flushLocked()
}

// List implements Store.
func (f *FileStore) List() []*Record { return f.inner.List() }

// Len implements Store.
func (f *FileStore) Len() int { return f.inner.Len() }

// Path is the file the outbox lives in.
func (f *FileStore) Path() string { return f.path }

func (f *FileStore) flushLocked() error {
	doc := storeDocument{Version: 1, Records: f.inner.List()}
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("outbox encode: %w", err)
	}
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("outbox dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".outbox-*")
	if err != nil {
		return fmt.Errorf("outbox temp: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("outbox permissions: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("outbox write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("outbox sync: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("outbox close: %w", err)
	}
	if err := os.Rename(name, f.path); err != nil {
		return fmt.Errorf("outbox rename: %w", err)
	}
	return nil
}
