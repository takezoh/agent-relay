package main

import (
	"net"
	"strings"
	"testing"
	"time"
)

// `run` is a resident process: connection failures are retried forever (see
// internal/wss), so anything that can never work must stop it at startup
// instead of looping invisibly.

func clearRelayEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"AGENT_RELAY_WS_URL",
		"AGENT_RELAY_DEVICE_NAME",
		"AGENT_RELAY_TOKEN_FILE",
		"AGENT_RELAY_CLIENT_ID",
		"AGENT_RELAY_CLIENT_SECRET",
		"AGENT_RELAY_STATE_DIR",
		"AGENT_RELAY_MCP_ADDR",
		"AGENT_RELAY_SELF_BOT_ID",
		"AGENT_RELAY_ORCA_FROM",
		"AGENT_RELAY_ORCA_MAILBOX",
		"AGENT_RELAY_SEND_TYPE",
		"AGENT_RELAY_MCP_TOOL_NAME",
		"AGENT_RELAY_REPLY_POLL_MS",
		"ORCA_BIN",
	} {
		t.Setenv(key, "")
	}
}

func TestRunExitsWithoutAWorkerURL(t *testing.T) {
	clearRelayEnv(t)
	err := runCommand(nil)
	if err == nil {
		t.Fatal("a missing Worker URL must stop run")
	}
	if !strings.Contains(err.Error(), "AGENT_RELAY_WS_URL") {
		t.Fatalf("the error must name the setting: %v", err)
	}
}

func TestRunExitsWithoutAServiceToken(t *testing.T) {
	clearRelayEnv(t)
	t.Setenv("AGENT_RELAY_WS_URL", "wss://relay.example.com/ws/device")
	t.Setenv("AGENT_RELAY_STATE_DIR", t.TempDir())

	done := make(chan error, 1)
	go func() { done <- runCommand(nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("run must exit when no Service Token is configured")
		}
		if !strings.Contains(err.Error(), "Service Token") {
			t.Fatalf("the error must name the missing token: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not exit; a missing token must not be retried")
	}
}

func TestRunExitsWhenTheLoopbackPortIsTaken(t *testing.T) {
	clearRelayEnv(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer busy.Close()

	t.Setenv("AGENT_RELAY_WS_URL", "wss://relay.example.com/ws/device")
	t.Setenv("AGENT_RELAY_STATE_DIR", t.TempDir())
	t.Setenv("AGENT_RELAY_CLIENT_ID", "test-client-id")
	t.Setenv("AGENT_RELAY_CLIENT_SECRET", "test-client-secret")
	t.Setenv("AGENT_RELAY_MCP_ADDR", busy.Addr().String())

	done := make(chan error, 1)
	go func() { done <- runCommand(nil) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("run must exit when the local MCP port cannot be bound")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not exit; an unusable loopback port must not be retried")
	}
}
