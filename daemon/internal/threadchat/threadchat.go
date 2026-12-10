// Package threadchat decides which Orca chat a relay message goes to: the
// first message of a relay thread starts a new chat on the bot, and later
// messages in the same thread go to that chat.
//
// A new chat loads the bot's tools when it starts, so a bot can always answer
// through the Local MCP tool, even when the tool was registered after the
// bot's other chats began. Keeping one chat per thread keeps the thread's
// earlier messages in front of the bot.
//
// Table holds the pure rules (which chat, what to forget, what to keep).
// Book adds the lock and the Store, so the mapping survives a restart.
package threadchat

import (
	"sort"
	"strings"
	"time"
)

// NewChat is the target for a thread that has no chat yet.
const NewChat = "new"

// Key is one relay thread as one bot sees it.
type Key struct {
	BotID    string
	ThreadID string
}

func (k Key) normal() Key {
	return Key{BotID: strings.ToLower(strings.TrimSpace(k.BotID)), ThreadID: strings.TrimSpace(k.ThreadID)}
}

// Entry is one thread's chat and when the relay last sent into it.
//
// StartedBy is the relay message whose send started the chat. Handing that
// message over again (its acknowledge was lost, say) must repeat the same
// send, `--chat new` under the same request id, so that Orca replays the
// first send instead of delivering a second copy into the chat.
type Entry struct {
	BotID     string    `json:"bot_id"`
	ThreadID  string    `json:"thread_id"`
	ChatID    string    `json:"chat_id"`
	StartedBy string    `json:"started_by,omitempty"`
	LastUsed  time.Time `json:"last_used"`
}

func (e Entry) key() Key { return Key{BotID: e.BotID, ThreadID: e.ThreadID}.normal() }

// Retention bounds the table. A thread quiet for longer than MaxAge starts a
// new chat if it continues, and past MaxEntries the least recently used
// threads go first. Zero values do not bound.
type Retention struct {
	MaxAge     time.Duration
	MaxEntries int
}

// DefaultRetention keeps a thread's chat for 30 days of quiet and at most 2000
// threads, which keeps the state file small.
var DefaultRetention = Retention{MaxAge: 30 * 24 * time.Hour, MaxEntries: 2000}

// Table maps threads to chats. The zero value is empty and ready.
type Table struct {
	entries map[Key]Entry
}

// FromEntries builds a table from stored entries. Entries without a bot,
// thread or chat are dropped, and for a repeated thread the latest use wins.
func FromEntries(entries []Entry) Table {
	t := Table{entries: map[Key]Entry{}}
	for _, e := range entries {
		k := e.key()
		if k.BotID == "" || k.ThreadID == "" || strings.TrimSpace(e.ChatID) == "" {
			continue
		}
		if old, ok := t.entries[k]; ok && old.LastUsed.After(e.LastUsed) {
			continue
		}
		e.BotID, e.ThreadID, e.ChatID = k.BotID, k.ThreadID, strings.TrimSpace(e.ChatID)
		t.entries[k] = e
	}
	return t
}

// Target is the chat for the thread's message messageID: the thread's chat,
// or NewChat when the thread has none or messageID is the one that started it.
func (t Table) Target(k Key, messageID string) string {
	if e, ok := t.entries[k.normal()]; ok && (e.StartedBy == "" || e.StartedBy != messageID) {
		return e.ChatID
	}
	return NewChat
}

// Record notes that the thread's message messageID landed in chatID at now.
// When chatID is not the thread's chat already, messageID becomes the one
// that started it. It reports whether the table changed.
func (t *Table) Record(k Key, chatID, messageID string, now time.Time) bool {
	k = k.normal()
	chatID = strings.TrimSpace(chatID)
	if k.BotID == "" || k.ThreadID == "" || chatID == "" || chatID == NewChat {
		return false
	}
	if t.entries == nil {
		t.entries = map[Key]Entry{}
	}
	e, ok := t.entries[k]
	if !ok || e.ChatID != chatID {
		e = Entry{BotID: k.BotID, ThreadID: k.ThreadID, ChatID: chatID, StartedBy: messageID}
	}
	e.LastUsed = now
	t.entries[k] = e
	return true
}

// Forget drops the thread's chat if it is still chatID (the chat Orca said is
// gone), so a newer chat recorded meanwhile is kept. It reports whether
// anything was dropped.
func (t *Table) Forget(k Key, chatID string) bool {
	k = k.normal()
	if e, ok := t.entries[k]; ok && e.ChatID == strings.TrimSpace(chatID) {
		delete(t.entries, k)
		return true
	}
	return false
}

// Prune applies the retention at now and reports how many entries it dropped.
func (t *Table) Prune(now time.Time, r Retention) int {
	dropped := 0
	if r.MaxAge > 0 {
		for k, e := range t.entries {
			if now.Sub(e.LastUsed) > r.MaxAge {
				delete(t.entries, k)
				dropped++
			}
		}
	}
	if r.MaxEntries > 0 && len(t.entries) > r.MaxEntries {
		entries := t.Entries()
		for _, e := range entries[r.MaxEntries:] {
			delete(t.entries, e.key())
			dropped++
		}
	}
	return dropped
}

// Entries lists the table, most recently used first (ties by bot and thread,
// so the order is stable).
func (t Table) Entries() []Entry {
	out := make([]Entry, 0, len(t.entries))
	for _, e := range t.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastUsed.Equal(out[j].LastUsed) {
			return out[i].LastUsed.After(out[j].LastUsed)
		}
		if out[i].BotID != out[j].BotID {
			return out[i].BotID < out[j].BotID
		}
		return out[i].ThreadID < out[j].ThreadID
	})
	return out
}

// Len is the number of threads with a chat.
func (t Table) Len() int { return len(t.entries) }
