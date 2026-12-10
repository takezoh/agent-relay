package orca

import (
	"regexp"
	"slices"
	"testing"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func TestRetryRequestIDIsAStableUUIDPerKeyAndServer(t *testing.T) {
	a := RetryRequestID("msg_0123456789ab/c915bfa1-c423-4deb-96f3-3552d45f0222", "")
	if !uuidPattern.MatchString(a) {
		t.Fatalf("%q is not the UUID shape Orca accepts", a)
	}
	if again := RetryRequestID("msg_0123456789ab/c915bfa1-c423-4deb-96f3-3552d45f0222", ""); again != a {
		t.Fatalf("not stable: %q != %q", again, a)
	}
	if other := RetryRequestID("msg_0123456789ac/c915bfa1-c423-4deb-96f3-3552d45f0222", ""); other == a {
		t.Fatal("another message must get another id")
	}
	if onSbx := RetryRequestID("msg_0123456789ab/c915bfa1-c423-4deb-96f3-3552d45f0222", "orca.sbx"); onSbx == a {
		t.Fatal("a send to another server must get another id")
	}
}

func TestSendArgsCarryTheRetryRequestOnlyWithAKey(t *testing.T) {
	c := New("orca")
	without, err := c.sendArgs(SendRequest{BotUUID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Body: "b"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(without, "--retry-request") {
		t.Fatalf("no key, no --retry-request: %v", without)
	}
	with, err := c.sendArgs(SendRequest{BotUUID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Body: "b", IdempotencyKey: "k"}, "orca.sbx")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(with, "--retry-request")
	if i < 0 || i+1 >= len(with) || with[i+1] != RetryRequestID("k", "orca.sbx") {
		t.Fatalf("args = %v", with)
	}
}
