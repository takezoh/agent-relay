package device

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/takezoh/orca-remote-mcp-muse/daemon/internal/orca"
)

const (
	devID = "c915bfa1-c423-4deb-96f3-3552d45f0222"
	qaID  = "11111111-2222-3333-4444-555555555555"
)

func sampleBots() []orca.Bot {
	return []orca.Bot{
		{ID: devID, Name: "Developer", Specialty: "code"},
		{ID: qaID, Name: "QA", Paused: true},
		{ID: "22222222-3333-4444-5555-666666666666", Name: "QA"},
	}
}

func TestResolveByUUIDIsCaseInsensitive(t *testing.T) {
	bot, err := Resolve(sampleBots(), strings.ToUpper(devID), "")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if bot.ID != devID || bot.Name != "Developer" {
		t.Fatalf("bot = %+v", bot)
	}
}

func TestResolveByNameIsUnambiguousOnly(t *testing.T) {
	bot, err := Resolve(sampleBots(), "", "Developer")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if bot.ID != devID {
		t.Fatalf("bot = %+v", bot)
	}

	_, err = Resolve(sampleBots(), "", "QA")
	if !errors.Is(err, ErrAmbiguousBot) {
		t.Fatalf("duplicate names must be ambiguous, got %v", err)
	}
}

func TestResolveMissing(t *testing.T) {
	if _, err := Resolve(sampleBots(), "", ""); !errors.Is(err, ErrMissingTarget) {
		t.Fatalf("want ErrMissingTarget, got %v", err)
	}
	if _, err := Resolve(sampleBots(), "33333333-4444-5555-6666-777777777777", ""); !errors.Is(err, ErrBotNotFound) {
		t.Fatalf("want ErrBotNotFound, got %v", err)
	}
	if _, err := Resolve(sampleBots(), "", "Nobody"); !errors.Is(err, ErrBotNotFound) {
		t.Fatalf("want ErrBotNotFound, got %v", err)
	}
	// A deleted bot must not be reachable through a stale name snapshot.
	if _, err := Resolve(nil, "", "Developer"); !errors.Is(err, ErrBotNotFound) {
		t.Fatalf("want ErrBotNotFound for empty inventory, got %v", err)
	}
}

func TestResolveRejectsNonUUID(t *testing.T) {
	if _, err := Resolve(sampleBots(), "Developer", ""); !errors.Is(err, ErrBotNotFound) {
		t.Fatalf("a name in the bot_id field must not resolve, got %v", err)
	}
}

func TestSnapshotUsesTTL(t *testing.T) {
	var calls int32
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	r := New(func(context.Context) ([]orca.Bot, error) {
		atomic.AddInt32(&calls, 1)
		return sampleBots(), nil
	}, time.Minute)
	r.Now = func() time.Time { return now }

	if _, err := r.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("snapshot should be cached, bot list called %d times", got)
	}
	now = now.Add(2 * time.Minute)
	if _, err := r.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("TTL expiry should refresh, bot list called %d times", got)
	}
}

func TestResolveAlwaysReReads(t *testing.T) {
	var calls int32
	bots := sampleBots()
	r := New(func(context.Context) ([]orca.Bot, error) {
		atomic.AddInt32(&calls, 1)
		return bots, nil
	}, time.Hour)
	if _, err := r.Resolve(context.Background(), devID, ""); err != nil {
		t.Fatal(err)
	}
	// The bot was renamed/deleted in Orca after the snapshot was cached.
	bots = []orca.Bot{{ID: qaID, Name: "QA"}}
	if _, err := r.Resolve(context.Background(), devID, ""); !errors.Is(err, ErrBotNotFound) {
		t.Fatalf("dispatch-time resolution must see the new list, got %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("Resolve must re-read the list every time, got %d calls", got)
	}
}

func TestSnapshotPropagatesErrors(t *testing.T) {
	boom := errors.New("orca missing")
	r := New(func(context.Context) ([]orca.Bot, error) { return nil, boom }, time.Minute)
	if _, err := r.Snapshot(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("want the underlying error, got %v", err)
	}
}

func TestPayloadShape(t *testing.T) {
	payload := Payload(sampleBots())
	if len(payload) != 3 {
		t.Fatalf("got %d entries", len(payload))
	}
	if payload[0].BotID != devID || payload[0].Name != "Developer" || payload[0].Specialty != "code" {
		t.Fatalf("first = %+v", payload[0])
	}
	if !payload[1].Paused {
		t.Fatalf("paused flag lost: %+v", payload[1])
	}
}
