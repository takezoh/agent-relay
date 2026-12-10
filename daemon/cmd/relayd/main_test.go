package main

import (
	"testing"
)

func TestNormalizedToolName(t *testing.T) {
	if got := normalizedToolName("agent-relay"); got != "agent_relay" {
		t.Fatalf("got %q", got)
	}
	if got := normalizedToolName(""); got != "agent_relay" {
		t.Fatalf("empty name should default to agent_relay, got %q", got)
	}
}

func TestRedactURLKeepsOnlySchemeAndHost(t *testing.T) {
	if got := redactURL("wss://relay.example.com/ws/device?token=secret"); got != "wss://relay.example.com" {
		t.Fatalf("got %q", got)
	}
	if got := redactURL("ws://127.0.0.1:8787"); got != "ws://127.0.0.1:8787" {
		t.Fatalf("got %q", got)
	}
}
