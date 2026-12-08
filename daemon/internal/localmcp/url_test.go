package localmcp

import (
	"context"
	"strings"
	"testing"
)

// The endpoint keeps the token in the path. URLFor changes only the host: a bot
// on this computer gets loopback, a bot in a sandbox VM gets the name the VM uses.
func TestURLForChangesOnlyTheHost(t *testing.T) {
	s, err := New(Options{Addr: "127.0.0.1:8765", Token: "tok", Accept: func(_ context.Context, _, _, _ string) (Accepted, error) {
		return Accepted{}, nil
	}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if got := s.URL(); got != "http://127.0.0.1:8765/t/tok/mcp" {
		t.Fatalf("URL = %q", got)
	}
	if got := s.URLFor("host.docker.internal"); got != "http://host.docker.internal:8765/t/tok/mcp" {
		t.Fatalf("URLFor = %q", got)
	}
}

// Listening on loopback stays the default and is required by config; the URL a
// bot gets is the only thing that changes per executor.
func TestNewStillRefusesANonLoopbackListener(t *testing.T) {
	_, err := New(Options{Addr: "0.0.0.0:8765", Accept: func(_ context.Context, _, _, _ string) (Accepted, error) {
		return Accepted{}, nil
	}})
	if err == nil || !strings.Contains(err.Error(), "not loopback") {
		t.Fatalf("want a loopback refusal, got %v", err)
	}
}
