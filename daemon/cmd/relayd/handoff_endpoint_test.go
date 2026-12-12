package main

import "testing"

func TestHandoffEndpoint(t *testing.T) {
	t.Run("explicit endpoint", func(t *testing.T) {
		t.Setenv("AGENT_RELAY_HANDOFF_ENDPOINT", "https://example.test/device/handoff/mcp")
		t.Setenv("AGENT_RELAY_WS_URL", "")
		got, err := handoffEndpoint()
		if err != nil || got != "https://example.test/device/handoff/mcp" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("derived from the router URL", func(t *testing.T) {
		t.Setenv("AGENT_RELAY_HANDOFF_ENDPOINT", "")
		t.Setenv("AGENT_RELAY_WS_URL", "wss://relay.example.com/device/ws")
		got, err := handoffEndpoint()
		if err != nil || got != "https://relay.example.com/device/handoff/mcp" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("local ws URL", func(t *testing.T) {
		t.Setenv("AGENT_RELAY_HANDOFF_ENDPOINT", "")
		t.Setenv("AGENT_RELAY_WS_URL", "ws://127.0.0.1:8787/device/ws")
		got, err := handoffEndpoint()
		if err != nil || got != "http://127.0.0.1:8787/device/handoff/mcp" {
			t.Fatalf("got %q, %v", got, err)
		}
	})
	t.Run("nothing configured", func(t *testing.T) {
		t.Setenv("AGENT_RELAY_HANDOFF_ENDPOINT", "")
		t.Setenv("AGENT_RELAY_WS_URL", "")
		if _, err := handoffEndpoint(); err == nil {
			t.Fatal("expected an error")
		}
	})
}
