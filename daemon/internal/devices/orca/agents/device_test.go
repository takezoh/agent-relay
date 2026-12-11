package agents

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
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

func TestAgentsShape(t *testing.T) {
	payload := Agents(sampleBots())
	if len(payload) != 3 {
		t.Fatalf("got %d entries", len(payload))
	}
	if payload[0].AgentID != devID || payload[0].Name != "Developer" || payload[0].Description != "code" {
		t.Fatalf("first = %+v", payload[0])
	}
	if !payload[1].Paused {
		t.Fatalf("paused flag lost: %+v", payload[1])
	}
}

// A cached snapshot must carry the time it was read, not the time of the call:
// the router reports that value to remote callers as observed_at.
func TestSnapshotReportsTheObservationTime(t *testing.T) {
	read := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	now := read
	r := New(func(context.Context) ([]orca.Bot, error) { return sampleBots(), nil }, time.Hour)
	r.Now = func() time.Time { return now }

	first, err := r.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !first.ObservedAt.Equal(read) {
		t.Fatalf("observed_at = %v, want the read time %v", first.ObservedAt, read)
	}

	now = read.Add(10 * time.Minute)
	second, err := r.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !second.ObservedAt.Equal(read) {
		t.Fatalf("a TTL-cached snapshot reported observed_at %v, want %v", second.ObservedAt, read)
	}
}

// Refresh is the connect-time and on-demand path (hello, bots_refresh): it
// re-reads even inside the TTL and stamps the new observation time.
func TestRefreshIgnoresTheTTL(t *testing.T) {
	var calls int32
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	bots := sampleBots()
	r := New(func(context.Context) ([]orca.Bot, error) {
		atomic.AddInt32(&calls, 1)
		return bots, nil
	}, time.Hour)
	r.Now = func() time.Time { return now }

	if _, err := r.Snapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	bots = []orca.Bot{{ID: qaID, Name: "QA"}}
	snap, err := r.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&calls); got != 2 {
		t.Fatalf("Refresh must re-read inside the TTL, bot list called %d times", got)
	}
	if !snap.ObservedAt.Equal(now) {
		t.Fatalf("observed_at = %v, want %v", snap.ObservedAt, now)
	}
	if len(snap.Bots) != 1 || snap.Bots[0].ID != qaID {
		t.Fatalf("Refresh returned the old inventory: %+v", snap.Bots)
	}
	cached, ok := r.Cached()
	if !ok || !cached.ObservedAt.Equal(now) {
		t.Fatalf("Cached = %+v, %v; want the refreshed snapshot", cached, ok)
	}
}

// A failed read must not look like an observation: Cached stays empty and the
// error is returned, so hello can send "no observation" instead of an empty
// bot list at the current time.
func TestFailedRefreshKeepsTheLastObservation(t *testing.T) {
	boom := errors.New("orca bot list exited 1")
	fail := false
	r := New(func(context.Context) ([]orca.Bot, error) {
		if fail {
			return nil, boom
		}
		return sampleBots(), nil
	}, time.Minute)

	if _, ok := r.Cached(); ok {
		t.Fatal("Cached must be empty before the first observation")
	}
	if _, err := r.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	fail = true
	if _, err := r.Refresh(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("want the underlying error, got %v", err)
	}
	cached, ok := r.Cached()
	if !ok || len(cached.Bots) != len(sampleBots()) {
		t.Fatalf("a failed read dropped the last snapshot: %+v, %v", cached, ok)
	}
}
