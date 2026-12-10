package threadchat

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

const (
	bot   = "c915bfa1-c423-4deb-96f3-3552d45f0222"
	other = "5b1f0c2e-8a77-4a1e-9a3f-2f6f0c9b7d11"
	chatA = "9ffa022f-ae45-4f46-ba27-dd3a479294a8"
	chatB = "e163946b-675f-4d60-a07b-ca40e3eab329"
)

var t0 = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

func TestAThreadStartsANewChatAndThenStaysInIt(t *testing.T) {
	var table Table
	k := Key{BotID: bot, ThreadID: "msg_root"}
	if got := table.Target(k, "msg_root"); got != NewChat {
		t.Fatalf("first message: %q, want a new chat", got)
	}
	if !table.Record(k, chatA, "msg_root", t0) {
		t.Fatal("Record reported no change")
	}
	if got := table.Target(Key{BotID: "C915BFA1-C423-4DEB-96F3-3552D45F0222", ThreadID: "msg_root"}, "msg_reply"); got != chatA {
		t.Fatalf("same thread (bot id in another case): %q, want %q", got, chatA)
	}
	if got := table.Target(Key{BotID: bot, ThreadID: "msg_other"}, "msg_other"); got != NewChat {
		t.Fatalf("another thread: %q, want a new chat", got)
	}
	if got := table.Target(Key{BotID: other, ThreadID: "msg_root"}, "msg_root"); got != NewChat {
		t.Fatalf("the same thread for another bot: %q, want a new chat", got)
	}
}

// The message that started a chat is handed over again exactly as before
// (`--chat new`, same request id), so Orca replays it; later messages and a
// thread's later chat are unaffected.
func TestTheStartingMessageRepeatsItsNewChatSend(t *testing.T) {
	var table Table
	k := Key{BotID: bot, ThreadID: "msg_root"}
	table.Record(k, chatA, "msg_root", t0)
	if got := table.Target(k, "msg_root"); got != NewChat {
		t.Fatalf("resend of the starting message: %q, want a new chat (the same send)", got)
	}
	table.Record(k, chatA, "msg_reply", t0.Add(time.Minute))
	if got := table.Target(k, "msg_root"); got != NewChat {
		t.Fatalf("a later message in the same chat changed who started it: %q", got)
	}
	table.Record(k, chatB, "msg_third", t0.Add(2*time.Minute))
	if got := table.Target(k, "msg_root"); got != chatB {
		t.Fatalf("after a new chat, the old starter goes to the thread's chat: %q", got)
	}
	if got := table.Target(k, "msg_third"); got != NewChat {
		t.Fatalf("the new chat's starter: %q, want a new chat", got)
	}
}

func TestNothingIsRecordedWithoutAChat(t *testing.T) {
	var table Table
	for _, tc := range []struct {
		k    Key
		chat string
	}{
		{Key{BotID: bot, ThreadID: "t"}, ""},
		{Key{BotID: bot, ThreadID: "t"}, NewChat},
		{Key{BotID: "", ThreadID: "t"}, chatA},
		{Key{BotID: bot, ThreadID: " "}, chatA},
	} {
		if table.Record(tc.k, tc.chat, "msg_x", t0) {
			t.Fatalf("Record(%+v, %q) changed the table", tc.k, tc.chat)
		}
	}
	if table.Len() != 0 {
		t.Fatalf("Len = %d", table.Len())
	}
}

// Forget drops only the chat Orca said is gone: a chat recorded for the thread
// since then is kept.
func TestForgetDropsOnlyTheGoneChat(t *testing.T) {
	var table Table
	k := Key{BotID: bot, ThreadID: "t"}
	table.Record(k, chatB, "msg_x", t0)
	if table.Forget(k, chatA) {
		t.Fatal("forgot a chat the thread no longer uses")
	}
	if !table.Forget(k, chatB) || table.Target(k, "msg_next") != NewChat {
		t.Fatal("the gone chat is still the thread's")
	}
}

func TestRetentionDropsQuietThreadsThenTheLeastRecentlyUsed(t *testing.T) {
	var table Table
	table.Record(Key{BotID: bot, ThreadID: "stale"}, chatA, "msg_x", t0.Add(-31*24*time.Hour))
	table.Record(Key{BotID: bot, ThreadID: "old"}, chatA, "msg_x", t0.Add(-2*time.Hour))
	table.Record(Key{BotID: bot, ThreadID: "mid"}, chatA, "msg_x", t0.Add(-time.Hour))
	table.Record(Key{BotID: bot, ThreadID: "new"}, chatB, "msg_x", t0)
	dropped := table.Prune(t0, Retention{MaxAge: 30 * 24 * time.Hour, MaxEntries: 2})
	if dropped != 2 {
		t.Fatalf("dropped %d, want 2", dropped)
	}
	var threads []string
	for _, e := range table.Entries() {
		threads = append(threads, e.ThreadID)
	}
	if len(threads) != 2 || threads[0] != "new" || threads[1] != "mid" {
		t.Fatalf("kept %v, want [new mid]", threads)
	}
	if table.Prune(t0, Retention{}) != 0 {
		t.Fatal("a zero retention must not drop anything")
	}
}

func TestStoredEntriesAreCleanedOnLoad(t *testing.T) {
	table := FromEntries([]Entry{
		{BotID: bot, ThreadID: "t", ChatID: chatA, LastUsed: t0.Add(-time.Hour)},
		{BotID: "C915BFA1-C423-4DEB-96F3-3552D45F0222", ThreadID: "t", ChatID: chatB, LastUsed: t0},
		{BotID: bot, ThreadID: "no-chat", ChatID: " ", LastUsed: t0},
		{BotID: "", ThreadID: "no-bot", ChatID: chatA, LastUsed: t0},
	})
	if table.Len() != 1 || table.Target(Key{BotID: bot, ThreadID: "t"}, "msg_next") != chatB {
		t.Fatalf("entries = %+v", table.Entries())
	}
}

func TestTheBookSurvivesARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", DefaultFileName)
	now := t0
	clock := func() time.Time { return now }
	book, err := Open(FileStore{Path: path}, DefaultRetention, clock)
	if err != nil {
		t.Fatalf("Open (no file yet): %v", err)
	}
	k := Key{BotID: bot, ThreadID: "msg_root"}
	if err := book.Record(k, chatA, "msg_root"); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %04o, want 0600", info.Mode().Perm())
		}
	}

	reopened, err := Open(FileStore{Path: path}, DefaultRetention, clock)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if got := reopened.Target(k, "msg_reply"); got != chatA {
		t.Fatalf("after restart: %q, want %q", got, chatA)
	}

	// A restart after the retention has passed starts the thread over.
	now = t0.Add(DefaultRetention.MaxAge + time.Hour)
	expired, err := Open(FileStore{Path: path}, DefaultRetention, clock)
	if err != nil {
		t.Fatalf("reopen later: %v", err)
	}
	if got := expired.Target(k, "msg_reply"); got != NewChat {
		t.Fatalf("after the retention: %q, want a new chat", got)
	}
	again, err := FileStore{Path: path}.Load()
	if err != nil || len(again) != 0 {
		t.Fatalf("the pruned table was not saved: %+v %v", again, err)
	}
}

func TestACorruptFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), DefaultFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(FileStore{Path: path}, DefaultRetention, nil); err == nil {
		t.Fatal("a corrupt file must not pass for an empty table")
	}
}

func TestBookSavesOnlyOnChange(t *testing.T) {
	store := &MemoryStore{}
	book, err := Open(store, DefaultRetention, func() time.Time { return t0 })
	if err != nil {
		t.Fatal(err)
	}
	k := Key{BotID: bot, ThreadID: "t"}
	_ = book.Record(k, NewChat, "msg_root")
	_ = book.Forget(k, chatA)
	if store.Saves != 0 {
		t.Fatalf("saved %d times without a change", store.Saves)
	}
	_ = book.Record(k, chatA, "msg_root")
	_ = book.Forget(k, chatA)
	if store.Saves != 2 {
		t.Fatalf("saves = %d, want 2", store.Saves)
	}
}
