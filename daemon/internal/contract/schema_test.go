package contract

// Contract tests: the frames this package produces must match the JSON Schema
// in protocol/schema, and the shared fixtures must decode into these types. The
// TypeScript side runs the same fixtures through its parsers
// (server/test/wire.spec.ts).

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/takezoh/agent-relay/protocol"
)

const protocolDir = "../../../protocol"

func loadSchema(t *testing.T, name string) *jsonschema.Resolved {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(protocolDir, "schema", name))
	if err != nil {
		t.Fatalf("read schema %s: %v", name, err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parse schema %s: %v", name, err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatalf("resolve schema %s: %v", name, err)
	}
	return resolved
}

func asJSON(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %T: %v", value, err)
	}
	return out
}

func validate(t *testing.T, schemaName string, value any) {
	t.Helper()
	if err := loadSchema(t, schemaName).Validate(asJSON(t, value)); err != nil {
		t.Errorf("%T does not match protocol/schema/%s: %v", value, schemaName, err)
	}
}

func TestVersionMatchesTheContract(t *testing.T) {
	if Version != protocol.Version() {
		t.Fatalf("contract.Version = %d, protocol/version = %d", Version, protocol.Version())
	}
}

// Every frame the daemon can produce matches its schema.
func TestGeneratedFramesMatchSchema(t *testing.T) {
	agents := []Agent{{AgentID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Name: "Developer", Description: "coding", Paused: true}}
	validate(t, "hello.json", NewHello(Device{Name: "studio", Platform: "linux/amd64", Version: "0.3.0"}, agents, "2026-12-06T12:00:00Z", nil))
	validate(t, "hello.json", NewHello(Device{Name: "studio", Platform: "linux/amd64", Version: "0.3.0"}, nil, "", nil))
	validate(t, "agents_snapshot.json", NewAgentsSnapshot(agents, "2026-12-06T12:00:00Z"))
	validate(t, "agents_snapshot.json", NewAgentsSnapshot(nil, "2026-12-06T12:00:00Z"))
	validate(t, "agents_refresh_failed.json", NewAgentsRefreshFailed("cli_timeout", "orca bot list timed out"))
	validate(t, "call.json", NewCall("d1_ab", agents[0].AgentID, "list_messages", json.RawMessage(`{"unread_only":true}`)))
	validate(t, "call.json", NewCall("d2_ab", agents[0].AgentID, "list_agents", nil))
	validate(t, "call.json", NewDeviceCall("d3_ab", "send_message", json.RawMessage(`{"to":"cf:remote-mcp/muse","body":"hi"}`)))
	validate(t, "ping.json", Ping{Type: TypePing})
	validate(t, "tool_result.json", NewToolResultError("tc_0123456789abcdef0123456789abcdef", "unknown_tool", "This device declares no tools."))
}

// The device fixtures decode into the Go types and encode back to the same JSON.
func TestDeviceFixturesRoundTrip(t *testing.T) {
	cases := map[string]any{
		"device-hello.json":                    &Hello{},
		"device-agents_snapshot.json":          &AgentsSnapshot{},
		"device-agents_refresh_failed.json":    &AgentsRefreshFailed{},
		"device-call.json":                     &Call{},
		"device-call-list_messages.json":       &Call{},
		"device-call-from-device.json":         &Call{},
		"device-ping.json":                     &Ping{},
		"device-hello-tools.json":              &Hello{},
		"device-tools_snapshot.json":           &ToolsSnapshot{},
		"device-tool_result.json":              &ToolResult{},
		"device-tool_result-error.json":        &ToolResult{},
	}
	for name, target := range cases {
		raw, err := os.ReadFile(filepath.Join(protocolDir, "fixtures", name))
		if err != nil {
			t.Fatal(err)
		}
		decoder := json.NewDecoder(bytesReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(target); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		var want, got any
		_ = json.Unmarshal(raw, &want)
		got = asJSON(t, target)
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s does not round-trip:\nwant %v\ngot  %v", name, want, got)
		}
	}
}

// The router fixtures decode into Inbound with the fields the daemon reads.
func TestRouterFixturesDecode(t *testing.T) {
	read := func(name string) Inbound {
		raw, err := os.ReadFile(filepath.Join(protocolDir, "fixtures", name))
		if err != nil {
			t.Fatal(err)
		}
		var frame Inbound
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		return frame
	}
	if f := read("router-welcome.json"); f.Type != TypeWelcome || f.Protocol != 1 || f.DeviceID == "" || f.Agents != 1 {
		t.Errorf("welcome = %+v", f)
	}
	if f := read("router-notify.json"); f.Type != TypeNotify || f.AgentID == "" {
		t.Errorf("notify = %+v", f)
	}
	if f := read("router-agents_refresh.json"); f.Type != TypeAgentsRefresh {
		t.Errorf("agents_refresh = %+v", f)
	}
	ok := read("router-call_result.json")
	var page MessagePage
	if err := json.Unmarshal(ok.Result, &page); err != nil || !ok.OK || len(page.Messages) != 2 || page.Messages[0].Body != "please review" {
		t.Errorf("call_result = %+v page=%+v err=%v", ok, page, err)
	}
	if page.Messages[0].From.Kind != SenderAgent || page.Messages[0].From.Address() != "cf:remote-mcp/muse" ||
		!page.Messages[0].From.CanReceive() {
		t.Errorf("an Agent's message must be answerable: %+v", page.Messages[0].From)
	}
	if second := page.Messages[1]; second.From.Kind != SenderDevice ||
		second.From.Address() != "ws:4f1c2a7e9b3d5a60.access:studio-mac" ||
		second.From.CanReceive() || second.State != "read" {
		t.Errorf("a device's message must carry its device id and no reply target: %+v", second)
	}
	failed := read("router-call_result-error.json")
	if failed.OK || failed.Error == nil || failed.Error.Code != "device_unreachable" || failed.Error.Status != 404 {
		t.Errorf("failed call_result = %+v", failed)
	}
	call := read("router-tool_call.json")
	if call.Type != TypeToolCall || call.CallID == "" || call.Tool != "build_status" || call.Caller == "" ||
		call.TimeoutMS != 30000 || call.RequestID != "retry-1" || len(call.Arguments) == 0 {
		t.Errorf("tool_call = %+v", call)
	}
	if f := read("router-error.json"); f.Type != TypeError || f.Code != "protocol_mismatch" || f.Message == "" {
		t.Errorf("error = %+v", f)
	}
}

func bytesReader(raw []byte) *bytes.Reader { return bytes.NewReader(raw) }
