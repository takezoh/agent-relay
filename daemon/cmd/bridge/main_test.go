package main

import (
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/dispatch"
)

func TestReplyHintNamesTheNormalisedTool(t *testing.T) {
	hint := replyHint("agent-relay") // Orca normalises '-' to '_'
	body := hint(&dispatch.Record{MessageID: "msg_1"})
	if !strings.Contains(body, "mcp__agent_relay__send_message") {
		t.Fatalf("hint = %q", body)
	}
	if !strings.Contains(body, `reply_to="msg_1"`) {
		t.Fatalf("hint must carry the reply token: %q", body)
	}
}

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
