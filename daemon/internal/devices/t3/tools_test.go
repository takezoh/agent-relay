package t3

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func definition(name string, padding int) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{ "name": %q, "description": %q, "inputSchema": {"type": "object"} }`, name, strings.Repeat("x", padding)))
}

func allowedNames() []string {
	names := make([]string, 0, len(Allowed))
	for _, tool := range Allowed {
		names = append(names, tool.Name)
	}
	return names
}

// The owner's decision: reads, thread operations and workflow runs, nothing
// else. Changing the allowlist must change this test.
func TestAllowedIsTheDecidedToolList(t *testing.T) {
	want := "t3_project_list,t3_project_read,t3_thread_list,t3_thread_read,t3_thread_search,t3_thread_wait," +
		"t3_thread_launch,t3_thread_send,t3_thread_interrupt,t3_thread_update,t3_thread_organize," +
		"t3_pending_request,t3_queue,t3_workflow"
	if got := strings.Join(allowedNames(), ","); got != want {
		t.Fatalf("Allowed = %s", got)
	}
}

func TestDeclareSkipsAToolT3ListsTwice(t *testing.T) {
	got := Declare([]json.RawMessage{definition("t3_thread_list", 0), definition("t3_thread_list", 1)})
	if len(got.Tools) != 0 || !strings.Contains(strings.Join(got.Skipped, "\n"), "t3_thread_list: T3 lists it twice") {
		t.Fatalf("declared %d, skipped %v", len(got.Tools), got.Skipped)
	}
}

func TestDeclareKeepsOnlyAllowedToolsInAllowedOrder(t *testing.T) {
	listed := []json.RawMessage{definition("t3_project_delete", 0), definition("t3_workflow", 0)}
	for i := len(Allowed) - 1; i >= 0; i-- {
		if Allowed[i].Name != "t3_workflow" {
			listed = append(listed, definition(Allowed[i].Name, 0))
		}
	}
	got := Declare(listed)
	var names []string
	for _, raw := range got.Tools {
		var head struct{ Name string }
		_ = json.Unmarshal(raw, &head)
		names = append(names, head.Name)
	}
	if strings.Join(names, ",") != strings.Join(allowedNames(), ",") {
		t.Fatalf("declared %v, want %v", names, allowedNames())
	}
	if _, ok := got.Names["t3_project_delete"]; ok {
		t.Fatal("a tool outside the allowlist was declared")
	}
	if len(got.Skipped) != 0 {
		t.Fatalf("skipped %v", got.Skipped)
	}
	if strings.Contains(string(got.Tools[0]), " ") {
		t.Fatalf("definition not compacted: %s", got.Tools[0])
	}
}

func TestDeclareSkipsMissingAndOversizedTools(t *testing.T) {
	got := Declare([]json.RawMessage{definition("t3_project_list", 0), definition("t3_thread_read", MaxToolBytes)})
	if len(got.Tools) != 1 || got.Names["t3_project_list"].Name == "" {
		t.Fatalf("declared %v", got.Names)
	}
	joined := strings.Join(got.Skipped, "\n")
	if !strings.Contains(joined, "t3_thread_read: ") || !strings.Contains(joined, "over 32768") {
		t.Fatalf("oversized tool not reported: %s", joined)
	}
	if !strings.Contains(joined, "t3_workflow: T3 does not list it") {
		t.Fatalf("missing tool not reported: %s", joined)
	}
}

func TestDeclareStopsAtTheListLimit(t *testing.T) {
	var listed []json.RawMessage
	for _, name := range allowedNames() {
		listed = append(listed, definition(name, 30*1024))
	}
	got := Declare(listed)
	total := 0
	for _, raw := range got.Tools {
		total += len(raw)
	}
	if total > MaxToolListBytes {
		t.Fatalf("declared %d bytes, over %d", total, MaxToolListBytes)
	}
	// Eight definitions of about 30 KiB fit in 256 KiB; the ninth does not.
	if len(got.Tools) != 8 || len(got.Skipped) != len(Allowed)-8 {
		t.Fatalf("declared %d, skipped %v", len(got.Tools), got.Skipped)
	}
}

func tool(name string) Tool {
	for _, t := range Allowed {
		if t.Name == name {
			return t
		}
	}
	panic(name)
}

func field(t *testing.T, raw json.RawMessage, name string) (string, bool) {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	v, ok := fields[name].(string)
	return v, ok
}

func TestWithRetryKeySetsTheKeyT3Knows(t *testing.T) {
	args := json.RawMessage(`{"title":"probe"}`)
	got, err := WithRetryKey(tool("t3_thread_launch"), args, "dev/bot", "r1")
	if err != nil {
		t.Fatal(err)
	}
	key, ok := field(t, got, "clientRequestId")
	if !ok || key != RetryKeyFor("dev/bot", "r1") {
		t.Fatalf("clientRequestId = %q", key)
	}
	again, _ := WithRetryKey(tool("t3_thread_launch"), args, "dev/bot", "r1")
	if k, _ := field(t, again, "clientRequestId"); k != key {
		t.Fatal("the same caller and request_id gave another key")
	}
	other, _ := WithRetryKey(tool("t3_thread_launch"), args, "dev/other", "r1")
	if k, _ := field(t, other, "clientRequestId"); k == key {
		t.Fatal("two callers share a key")
	}
}

func TestWithRetryKeyLeavesOtherCallsAlone(t *testing.T) {
	cases := []struct {
		name, tool, args, requestID string
	}{
		{"no request_id", "t3_thread_launch", `{"title":"t"}`, ""},
		{"tool without a key", "t3_thread_organize", `{"action":"archive"}`, "r1"},
		{"workflow action other than start", "t3_workflow", `{"action":"cancel","runId":"x"}`, "r1"},
		{"caller's own key", "t3_thread_launch", `{"title":"t","clientRequestId":"mine"}`, "r1"},
	}
	for _, c := range cases {
		got, err := WithRetryKey(tool(c.tool), json.RawMessage(c.args), "dev/bot", c.requestID)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if string(got) != c.args {
			t.Fatalf("%s: %s, want %s", c.name, got, c.args)
		}
	}
	start, _ := WithRetryKey(tool("t3_workflow"), json.RawMessage(`{"action":"start","workflow":"w"}`), "dev/bot", "r1")
	if k, ok := field(t, start, "idempotencyKey"); !ok || k != RetryKeyFor("dev/bot", "r1") {
		t.Fatalf("workflow start idempotencyKey = %q", k)
	}
}

func TestWithRetryKeyRefusesArgumentsThatAreNotAnObject(t *testing.T) {
	for _, args := range []string{`[]`, `null`, `"x"`} {
		if _, err := WithRetryKey(tool("t3_thread_list"), json.RawMessage(args), "dev/bot", ""); err == nil {
			t.Fatalf("%s accepted", args)
		}
	}
}
