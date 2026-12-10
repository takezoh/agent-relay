package wire

// Contract tests: the frames this package produces must match the JSON Schema
// in protocol/schema, and the shared fixtures must decode into these types and
// encode back to the same JSON. The TypeScript side runs the same fixtures
// through its parser (server/test/protocol.spec.ts), so a shape change that
// only one side makes fails a test instead of a live connection.
//
// The schema and fixtures are the contract; when they change, this package
// changes with them.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

const protocolDir = "../../../protocol/v1"

const (
	fixtureMessageID = "msg_0123456789ab"
	fixtureOrcaID    = "msg_0219ae473770"
)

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

// asJSON turns a Go value into the generic JSON value the validator expects.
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
	instance := asJSON(t, value)
	if err := loadSchema(t, schemaName).Validate(instance); err != nil {
		t.Errorf("%T does not match protocol/schema/%s: %v\nframe: %s", value, schemaName, err, mustJSON(t, instance))
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		return "<unencodable>"
	}
	return string(raw)
}

// TestGeneratedFramesMatchSchema covers every frame the daemon can produce,
// including both ack stages.
func TestGeneratedFramesMatchSchema(t *testing.T) {
	hello := NewHello(Device{
		ClientID:      "4f1c2a7e9b3d5a60.access",
		Name:          "studio-mac",
		Platform:      "darwin/arm64",
		DaemonVersion: "0.2.0",
	}, []Bot{{BotID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Name: "Developer", Specialty: "coding", Paused: true}}, "2026-12-06T11:59:58Z")

	cases := []struct {
		schema string
		frame  any
	}{
		{"hello.json", hello},
		{"ack.json", NewDaemonAck(fixtureMessageID)},
		{"ack.json", NewAck(fixtureMessageID, fixtureOrcaID)},
		{"nack.json", NewNack(fixtureMessageID, "orca orchestration send timed out", "cli_timeout")},
		{"reply.json", NewReply(fixtureMessageID, fixtureOrcaID, ReplyKindReply, "LGTM", "orca_session_id:aaa")},
		{"reply.json", NewReply(fixtureMessageID, "msg_8c31f0a42d67", ReplyKindProgress, "running the migration now", "orca_session_id:aaa")},
		{"bots_snapshot.json", NewBotsSnapshot([]Bot{{BotID: "c915bfa1-c423-4deb-96f3-3552d45f0222", Name: "Developer", Specialty: "coding"}}, "2026-12-06T12:00:05Z")},
		{"bots_snapshot.json", NewBotsSnapshot(nil, "2026-12-06T12:00:05Z")},
		{"bots_refresh_failed.json", NewBotsRefreshFailed("cli_timeout", "orca bot list timed out after 120s")},
	}
	for _, tc := range cases {
		validate(t, tc.schema, tc.frame)
	}
}

// TestAckStagesStayDistinct pins the two shapes: a daemon-stage ack carries no
// Orca id (nothing has been sent yet), and an Orca-stage ack carries one.
func TestAckStagesStayDistinct(t *testing.T) {
	daemonAck := asJSON(t, NewDaemonAck(fixtureMessageID)).(map[string]any)
	if daemonAck["stage"] != StageDaemon {
		t.Fatalf("daemon ack stage = %v", daemonAck["stage"])
	}
	if _, ok := daemonAck["orca_message_id"]; ok {
		t.Fatalf("a daemon ack must not carry orca_message_id: %v", daemonAck)
	}

	orcaAck := asJSON(t, NewAck(fixtureMessageID, fixtureOrcaID)).(map[string]any)
	if orcaAck["stage"] != StageOrca || orcaAck["orca_message_id"] != fixtureOrcaID {
		t.Fatalf("orca ack = %v", orcaAck)
	}
}

// TestVersionMatchesFile keeps hello's protocol field, the Go constant, and the
// shared version file in step.
func TestVersionMatchesFile(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(protocolDir, "version"))
	if err != nil {
		t.Fatalf("read protocol/version: %v", err)
	}
	fromFile, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("protocol/version is not an integer: %q", string(raw))
	}
	if fromFile != Version {
		t.Fatalf("protocol/version = %d but wire.Version = %d", fromFile, Version)
	}
	if got := NewHello(Device{}, nil, "").Protocol; got != fromFile {
		t.Fatalf("hello.protocol = %d but protocol/version = %d", got, fromFile)
	}
}

// TestDaemonFixturesMatchSchema validates every daemon -> router fixture and
// decodes it into the Go type, which must re-encode to the same JSON.
func TestDaemonFixturesMatchSchema(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(protocolDir, "fixtures"))
	if err != nil {
		t.Fatalf("read fixtures: %v", err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "daemon-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		seen[fixtureSchema(name)] = true
		raw, err := os.ReadFile(filepath.Join(protocolDir, "fixtures", name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		var instance any
		if err := json.Unmarshal(raw, &instance); err != nil {
			t.Fatalf("fixture %s is not JSON: %v", name, err)
		}
		schemaName := fixtureSchema(name)
		if err := loadSchema(t, schemaName).Validate(instance); err != nil {
			t.Errorf("fixture %s does not match protocol/schema/%s: %v", name, schemaName, err)
			continue
		}
		decoded := decodeDaemonFrame(t, name, raw)
		if got := asJSON(t, decoded); !reflect.DeepEqual(got, instance) {
			t.Errorf("fixture %s does not round-trip through %T:\n got: %s\nwant: %s", name, decoded, mustJSON(t, got), mustJSON(t, instance))
		}
	}
	// A fixture disappearing is a contract change too.
	for _, want := range []string{"ack.json", "hello.json", "nack.json", "reply.json", "bots_snapshot.json", "bots_refresh_failed.json"} {
		if !seen[want] {
			t.Errorf("no daemon fixture for protocol/schema/%s", want)
		}
	}
}

// fixtureSchema maps a fixture file name to the schema it demonstrates:
// daemon-ack-daemon.json / daemon-ack-orca.json are the two ack stages, and
// daemon-nack-*.json are nack frames with different codes.
func fixtureSchema(name string) string {
	base := strings.TrimSuffix(strings.TrimPrefix(name, "daemon-"), ".json")
	switch {
	case base == "ack-daemon" || base == "ack-orca":
		return "ack.json"
	case strings.HasPrefix(base, "nack-"):
		// daemon-nack-unknown.json is the same schema with another code.
		return "nack.json"
	case strings.HasPrefix(base, "reply-"):
		// daemon-reply-progress.json is the same frame with another kind.
		return "reply.json"
	default:
		return base + ".json"
	}
}

// routerFixtureSchema does the same for the router -> daemon fixtures;
// worker-ack_recorded-*.json are the two stages of one schema.
func routerFixtureSchema(name string) string {
	base := strings.TrimSuffix(strings.TrimPrefix(name, "worker-"), ".json")
	if strings.HasPrefix(base, "ack_recorded-") {
		return "ack_recorded.json"
	}
	return base + ".json"
}

// TestRouterFixturesMatchSchema is the other direction of
// TestDaemonFixturesMatchSchema: every router -> daemon fixture must match its
// schema and must decode into the type the daemon reads (Inbound), so a field
// the Worker adds and this package does not know is caught here.
func TestRouterFixturesMatchSchema(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(protocolDir, "fixtures"))
	if err != nil {
		t.Fatalf("read fixtures: %v", err)
	}
	seen := map[string]bool{}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "worker-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(protocolDir, "fixtures", name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		var instance any
		if err := json.Unmarshal(raw, &instance); err != nil {
			t.Fatalf("fixture %s is not JSON: %v", name, err)
		}
		schemaName := routerFixtureSchema(name)
		seen[schemaName] = true
		if err := loadSchema(t, schemaName).Validate(instance); err != nil {
			t.Errorf("fixture %s does not match protocol/schema/%s: %v", name, schemaName, err)
			continue
		}
		var frame Inbound
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Errorf("fixture %s does not decode into Inbound: %v", name, err)
			continue
		}
		if frame.Type == "" {
			t.Errorf("fixture %s decoded without a type", name)
		}
	}
	for _, want := range []string{"ack_recorded.json", "bots_refresh.json", "dispatch.json", "error.json", "pong.json", "welcome.json"} {
		if !seen[want] {
			t.Errorf("no worker fixture for protocol/schema/%s", want)
		}
	}
}

// TestErrorFixtureKeepsItsMessageString pins the error frame's `message`: it is
// a string (the id the router could not use), not a dispatch payload object.
// The daemon needs the id to name the delivery it must stop calling delivered.
func TestErrorFixtureKeepsItsMessageString(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(protocolDir, "fixtures", "worker-error.json"))
	if err != nil {
		t.Fatalf("read worker-error.json: %v", err)
	}
	var frame Inbound
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("decode worker-error.json: %v", err)
	}
	if frame.Type != TypeError || frame.Code != "unknown_message" {
		t.Fatalf("fixture is not an unknown_message error: %+v", frame)
	}
	if frame.Message != nil {
		t.Fatalf("an error message must not decode as a dispatch payload: %+v", frame.Message)
	}
	if frame.MessageText != "msg_0123456789ab" {
		t.Fatalf("error message = %q, want msg_0123456789ab", frame.MessageText)
	}
}

// TestDispatchFixtureCarriesVersionAndExpiry pins the two fields C-8 added to
// the dispatch frame: the revision and the message's deadline, both at frame
// level next to attempt (protocol/schema/dispatch.json).
func TestDispatchFixtureCarriesVersionAndExpiry(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(protocolDir, "fixtures", "worker-dispatch.json"))
	if err != nil {
		t.Fatalf("read worker-dispatch.json: %v", err)
	}
	var frame Inbound
	if err := json.Unmarshal(raw, &frame); err != nil {
		t.Fatalf("decode worker-dispatch.json: %v", err)
	}
	if frame.Type != TypeDispatch || frame.Message == nil || frame.Message.MessageID == "" {
		t.Fatalf("fixture is not a dispatch frame: %s", raw)
	}
	if frame.Protocol != Version {
		t.Fatalf("dispatch.protocol = %d, want %d", frame.Protocol, Version)
	}
	if frame.Attempt < 1 {
		t.Fatalf("dispatch.attempt = %d, want 1-based", frame.Attempt)
	}
	deadline, err := time.Parse(time.RFC3339, frame.ExpiresAt)
	if err != nil {
		t.Fatalf("dispatch.expires_at = %q: %v", frame.ExpiresAt, err)
	}
	created, err := time.Parse(time.RFC3339, frame.Message.CreatedAt)
	if err != nil {
		t.Fatalf("message.created_at = %q: %v", frame.Message.CreatedAt, err)
	}
	if !deadline.After(created) {
		t.Fatalf("expires_at %s is not after created_at %s", deadline, created)
	}
}

// decodeDaemonFrame parses a fixture with the type the daemon would use for
// that frame, so a field the Go type does not know is caught by the round-trip
// comparison above.
func decodeDaemonFrame(t *testing.T, name string, raw []byte) any {
	t.Helper()
	var probe struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	var target any
	switch probe.Type {
	case TypeHello:
		target = &Hello{}
	case TypeAck:
		target = &Ack{}
	case TypeNack:
		target = &Nack{}
	case TypeReply:
		target = &Reply{}
	case TypeBotsSnapshot:
		target = &BotsSnapshot{}
	case TypeBotsRefreshFailed:
		target = &BotsRefreshFailed{}
	case "ping", "pong":
		target = &Inbound{}
	default:
		t.Fatalf("fixture %s has an unexpected type %q", name, probe.Type)
	}
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("fixture %s does not decode: %v", name, err)
	}
	return target
}
