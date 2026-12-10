package threadchat

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Store keeps the entries between runs.
type Store interface {
	Load() ([]Entry, error)
	Save(entries []Entry) error
}

// Book is the table the daemon uses: one lock around a Table, the retention
// applied on every change, and every change saved to the Store.
type Book struct {
	mu        sync.Mutex
	table     Table
	store     Store
	retention Retention
	now       func() time.Time
}

// Open loads the stored entries and applies the retention. A nil now uses the
// wall clock.
func Open(store Store, retention Retention, now func() time.Time) (*Book, error) {
	if now == nil {
		now = time.Now
	}
	entries, err := store.Load()
	if err != nil {
		return nil, err
	}
	b := &Book{table: FromEntries(entries), store: store, retention: retention, now: now}
	if b.table.Prune(now(), retention) > 0 {
		if err := b.saveLocked(); err != nil {
			return nil, err
		}
	}
	return b, nil
}

// Target is the chat for the thread's message messageID, or NewChat.
func (b *Book) Target(k Key, messageID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.table.Target(k, messageID)
}

// Record notes the chat a thread's message landed in and saves the table.
// The table in memory changes even when saving fails, so this run keeps
// using the chat; the error says the next run may not.
func (b *Book) Record(k Key, chatID, messageID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.table.Record(k, chatID, messageID, b.now()) {
		return nil
	}
	b.table.Prune(b.now(), b.retention)
	return b.saveLocked()
}

// Forget drops the thread's chat if it is still chatID, and saves the table.
func (b *Book) Forget(k Key, chatID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.table.Forget(k, chatID) {
		return nil
	}
	return b.saveLocked()
}

// Len is the number of threads with a chat.
func (b *Book) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.table.Len()
}

func (b *Book) saveLocked() error {
	return b.store.Save(b.table.Entries())
}

// MemoryStore keeps the entries in memory (tests, and runs without a state
// directory).
type MemoryStore struct {
	mu      sync.Mutex
	entries []Entry
	Saves   int
}

// Load implements Store.
func (m *MemoryStore) Load() ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Entry(nil), m.entries...), nil
}

// Save implements Store.
func (m *MemoryStore) Save(entries []Entry) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append([]Entry(nil), entries...)
	m.Saves++
	return nil
}

// FileStore keeps the entries in one JSON file (mode 0600), replaced
// atomically on every save.
type FileStore struct {
	Path string
}

// DefaultFileName is the file in the daemon's state directory.
const DefaultFileName = "thread-chats.json"

type fileFormat struct {
	Version int     `json:"version"`
	Chats   []Entry `json:"chats"`
}

// Load implements Store. A missing file is an empty table.
func (f FileStore) Load() ([]Entry, error) {
	raw, err := os.ReadFile(f.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("thread chats read %s: %w", f.Path, err)
	}
	var file fileFormat
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("thread chats %s: %w", f.Path, err)
	}
	if file.Version != 1 {
		return nil, fmt.Errorf("thread chats %s: version %d is not supported", f.Path, file.Version)
	}
	return file.Chats, nil
}

// Save implements Store.
func (f FileStore) Save(entries []Entry) error {
	if entries == nil {
		entries = []Entry{}
	}
	raw, err := json.MarshalIndent(fileFormat{Version: 1, Chats: entries}, "", "  ")
	if err != nil {
		return fmt.Errorf("thread chats encode: %w", err)
	}
	dir := filepath.Dir(f.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("thread chats dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".thread-chats-*")
	if err != nil {
		return fmt.Errorf("thread chats temp: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("thread chats permissions: %w", err)
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return fmt.Errorf("thread chats write: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("thread chats close: %w", err)
	}
	if err := os.Rename(name, f.Path); err != nil {
		return fmt.Errorf("thread chats rename: %w", err)
	}
	return nil
}
