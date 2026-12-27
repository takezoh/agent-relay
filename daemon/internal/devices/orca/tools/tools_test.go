package tools

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

func decodeMap(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %T: %v", value, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return out
}

func jsonMap(t *testing.T, text string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("bad fixture JSON: %v", err)
	}
	return out
}

const needsYouItemJSON = `{
  "number":12,"uid":"u1","title":"Rotate the staging certificate","status":"needs_you","description":"long markdown","doneMeans":"Staging serves the new certificate.",
  "assignee":{"kind":"bot","botId":"00000000-0000-4000-8000-000000000001","name":"Example Bot"},
  "owner":{"botId":"00000000-0000-4000-8000-000000000001","name":"Example Bot"},
  "chat":{"id":"c1","kind":"home","title":"Home"},"madeBy":null,
  "wait":null,
  "question":{"eventId":"e100","gist":"The fix passed review.","text":"The fix passed review. ...","decisions":[{"question":"Merge and deploy now?","replies":[{"label":"Merge and deploy","recommended":true},{"label":"Merge only","recommended":false}]}]},
  "links":[
   {"kind":"dispatch","ref":"ctx_0000000000a1","latest":"ctx_0000000000a2","title":"Fix","state":"completed","agent":"claude","host":null,"startedAt":1798111861000,"settledAt":1798114424836,"report":{"subject":"...","body":"..."},"reason":null,"pr":{"url":"https://example.invalid/example/repo/pull/1","state":"open","number":1}},
   {"kind":"pr","ref":"example/repo#2","pr":{"url":"https://example.invalid/example/repo/pull/2","state":"merged","number":2}},
   {"kind":"automation","ref":"a1","name":"Check","active":true,"wakesAt":1798189200000}],
  "version":3,"lastEventId":"e101","othersLastEventId":null,"snoozedUntil":null,"closeNote":null,
  "createdAt":1798000000000,"updatedAt":1798100000000,"lastActivityAt":1798100000000,"closedAt":null
}`

const waitingItemJSON = `{
  "number":13,"title":"Wait for CI","status":"waiting","doneMeans":"",
  "assignee":{"kind":"bot","name":"Example Bot"},
  "wait":{"text":"CI on #47","at":1798115515586},
  "question":{"eventId":"e200","gist":"g","text":"t","decisions":[
    {"question":"Choose?","multi":true,"replies":[
      {"label":"A","recommended":true,"detail":"First option"},
      {"label":"B","recommended":false}]},
    {"question":"One?","multi":false,"replies":[{"label":"Yes","recommended":true}]}]},
  "links":[{"kind":"dispatch","ref":"ctx_only","title":"Only ref","state":"running","startedAt":null,"settledAt":null}],
  "version":1,"lastEventId":"e201","createdAt":null,"updatedAt":null,"closedAt":null
}`

func TestProjectItemFromOrcaJSON(t *testing.T) {
	var item orca.Item
	if err := json.Unmarshal([]byte(needsYouItemJSON), &item); err != nil {
		t.Fatalf("decode item: %v", err)
	}
	want := jsonMap(t, `{
	  "number":12,"title":"Rotate the staging certificate","status":"needs_you",
	  "assignee":{"kind":"bot","name":"Example Bot"},
	  "done_means":"Staging serves the new certificate.",
	  "wait":null,
	  "question":{"event_id":"e100","gist":"The fix passed review.","text":"The fix passed review. ...","decisions":[{"question":"Merge and deploy now?","replies":[{"label":"Merge and deploy","recommended":true},{"label":"Merge only","recommended":false}]}]},
	  "workers":[{"dispatch":"ctx_0000000000a2","title":"Fix","state":"completed","started_at":"2026-12-24T11:31:01.000Z","settled_at":"2026-12-24T12:13:44.836Z"}],
	  "prs":["https://example.invalid/example/repo/pull/1","https://example.invalid/example/repo/pull/2"],
	  "created_at":"2026-12-23T04:26:40.000Z","updated_at":"2026-12-24T08:13:20.000Z","closed_at":null,
	  "version":3,"last_event_id":"e101"
	}`)
	got := decodeMap(t, ProjectItem(item))
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("projection mismatch\n got: %v\nwant: %v", got, want)
	}
	if _, ok := got["description"]; ok {
		t.Fatal("the list shape must not include description")
	}

	var waiting orca.Item
	if err := json.Unmarshal([]byte(waitingItemJSON), &waiting); err != nil {
		t.Fatalf("decode waiting item: %v", err)
	}
	waitingView := decodeMap(t, ProjectItem(waiting))
	wait := waitingView["wait"].(map[string]any)
	if wait["text"] != "CI on #47" || wait["at"] != "2026-12-24T12:31:55.586Z" {
		t.Fatalf("wait = %v", wait)
	}
	question := waitingView["question"].(map[string]any)
	decisions := question["decisions"].([]any)
	first := decisions[0].(map[string]any)
	second := decisions[1].(map[string]any)
	if first["multi"] != true || second["multi"] != false {
		t.Fatalf("multi must pass through when Orca returned it: %v / %v", first, second)
	}
	firstReplies := first["replies"].([]any)
	detailReply := firstReplies[0].(map[string]any)
	if detailReply["detail"] != "First option" {
		t.Fatalf("detail = %v", detailReply)
	}
	if _, has := firstReplies[1].(map[string]any)["detail"]; has {
		t.Fatalf("detail must be absent when Orca did not return it: %v", firstReplies[1])
	}
	if _, has := second["replies"].([]any)[0].(map[string]any)["detail"]; has {
		t.Fatalf("detail must be absent on the second decision")
	}
	if waitingView["created_at"] != nil || waitingView["updated_at"] != nil || waitingView["closed_at"] != nil {
		t.Fatalf("absent times must be null: %v", waitingView)
	}
	workers := waitingView["workers"].([]any)
	w := workers[0].(map[string]any)
	if w["dispatch"] != "ctx_only" || w["started_at"] != nil || w["settled_at"] != nil {
		t.Fatalf("dispatch ref fallback or null times wrong: %v", w)
	}
	if prs, ok := waitingView["prs"].([]any); !ok || len(prs) != 0 {
		t.Fatalf("prs must be an empty array: %v", waitingView["prs"])
	}
}

func TestProjectItemCloseNote(t *testing.T) {
	var closed orca.Item
	closedJSON := `{"number":5,"title":"Done","status":"closed","closeNote":"Shipped in #7","version":2,"closedAt":1798100000000}`
	if err := json.Unmarshal([]byte(closedJSON), &closed); err != nil {
		t.Fatalf("decode closed item: %v", err)
	}
	if got := decodeMap(t, ProjectItem(closed))["close_note"]; got != "Shipped in #7" {
		t.Fatalf("close_note = %v, want %q", got, "Shipped in #7")
	}

	var nullNote orca.Item
	if err := json.Unmarshal([]byte(needsYouItemJSON), &nullNote); err != nil {
		t.Fatalf("decode item with null closeNote: %v", err)
	}
	if _, has := decodeMap(t, ProjectItem(nullNote))["close_note"]; has {
		t.Fatal("close_note must be absent when Orca returned null")
	}
}

func TestProjectItemDeduplicatesPRsInLinkOrder(t *testing.T) {
	item := orca.Item{
		Number: 1,
		Links: []orca.ItemLink{
			{Kind: "pr", PR: &orca.ItemPR{URL: "https://example.invalid/pull/2"}},
			{Kind: "dispatch", PR: &orca.ItemPR{URL: "https://example.invalid/pull/1"}},
			{Kind: "pr", PR: &orca.ItemPR{URL: "https://example.invalid/pull/2"}},
			{Kind: "automation", PR: &orca.ItemPR{URL: "https://example.invalid/pull/9"}},
			{Kind: "pr", PR: &orca.ItemPR{URL: "https://example.invalid/pull/1"}},
		},
	}
	got := ProjectItem(item).PRs
	want := []string{"https://example.invalid/pull/2", "https://example.invalid/pull/1"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prs = %v, want %v", got, want)
	}
}

// Orca's own rule: blocked or waiting needs a person; working or done does
// not; only a live agent's state counts, except a wait Orca's probe proved.
func TestWaitingOnHuman(t *testing.T) {
	proved := orca.AgentWait{Looked: true, Waiting: true, Reason: "interactive prompt", Source: "hook"}
	cases := []struct {
		name   string
		worker orca.Worker
		want   string
	}{
		{"chat worker at a permission prompt", orca.Worker{Liveness: "live", AgentState: "blocked"}, WaitingYes},
		{"agent that reports waiting", orca.Worker{Liveness: "live", AgentState: "waiting"}, WaitingYes},
		{"working", orca.Worker{Liveness: "live", AgentState: "working"}, WaitingNo},
		{"idle at its prompt, waiting for mail", orca.Worker{Liveness: "live", AgentState: "done"}, WaitingNo},
		{"probe looked and found no wait", orca.Worker{Liveness: "live", AgentState: "working", Wait: orca.AgentWait{Looked: true}}, WaitingNo},
		{"probe found a prompt", orca.Worker{Liveness: "live", AgentState: "working", Wait: proved}, WaitingYes},
		{"probe found a prompt, liveness not proven", orca.Worker{Liveness: "unverifiable", Wait: proved}, WaitingYes},
		{"exited", orca.Worker{Liveness: "exited", AgentState: "blocked"}, WaitingNo},
		{"blocked but liveness not proven", orca.Worker{Liveness: "unverifiable", AgentState: "blocked"}, WaitingUnknown},
		{"live with no agent state", orca.Worker{Liveness: "live"}, WaitingUnknown},
		{"live with a state Orca may add later", orca.Worker{Liveness: "live", AgentState: "unknown"}, WaitingUnknown},
		{"nothing read", orca.Worker{}, WaitingUnknown},
	}
	for _, c := range cases {
		if got := WaitingOnHuman(c.worker); got != c.want {
			t.Errorf("%s: WaitingOnHuman = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDefinitionsHaveOneReadOnlyTool(t *testing.T) {
	defs := Definitions()
	if len(defs) != 1 {
		t.Fatalf("definitions = %d", len(defs))
	}
	wantNames := []string{"list_items"}
	for i, raw := range defs {
		var def struct {
			Name        string `json:"name"`
			Title       string `json:"title"`
			Description string `json:"description"`
			InputSchema struct {
				Type                 string `json:"type"`
				AdditionalProperties *bool  `json:"additionalProperties"`
				Properties           map[string]struct {
					Type string   `json:"type"`
					Enum []string `json:"enum"`
				} `json:"properties"`
			} `json:"inputSchema"`
			Annotations map[string]bool `json:"annotations"`
		}
		if err := json.Unmarshal(raw, &def); err != nil {
			t.Fatalf("definition %d: %v", i, err)
		}
		if def.Name != wantNames[i] || def.Title == "" || def.Description == "" {
			t.Fatalf("definition %d = %+v", i, def)
		}
		if def.InputSchema.Type != "object" || def.InputSchema.AdditionalProperties == nil || *def.InputSchema.AdditionalProperties {
			t.Fatalf("%s schema must be an object with additionalProperties:false: %s", def.Name, raw)
		}
		if !def.Annotations["readOnlyHint"] {
			t.Fatalf("%s must be read-only: %v", def.Name, def.Annotations)
		}
	}
	var list struct {
		InputSchema struct {
			Properties map[string]struct {
				Items struct {
					Enum []string `json:"enum"`
				} `json:"items"`
			} `json:"properties"`
		} `json:"inputSchema"`
	}
	_ = json.Unmarshal(defs[0], &list)
	gotEnum := list.InputSchema.Properties["statuses"].Items.Enum
	if !reflect.DeepEqual(gotEnum, []string{"needs_you", "in_progress", "waiting", "planned"}) {
		t.Fatalf("statuses enum = %v", gotEnum)
	}
}

func TestParseListItemsDefaultsAndValues(t *testing.T) {
	args, err := ParseListItems(json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("empty args: %v", err)
	}
	if args.Bots != nil || !reflect.DeepEqual(args.Statuses, DefaultStatuses) || args.ClosedSince != nil {
		t.Fatalf("defaults = %+v", args)
	}
	args, err = ParseListItems(json.RawMessage(`{
	  "bots":["00000000-0000-4000-8000-000000000001"],
	  "statuses":["needs_you","waiting"],
	  "closed_since":"2026-12-24T01:00:00.000Z"
	}`))
	if err != nil {
		t.Fatalf("full args: %v", err)
	}
	if len(args.Bots) != 1 || !reflect.DeepEqual(args.Statuses, []string{"needs_you", "waiting"}) ||
		args.ClosedSince == nil || !args.ClosedSince.Equal(time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)) {
		t.Fatalf("args = %+v", args)
	}
}

func TestParsersRejectBadArguments(t *testing.T) {
	manyBots := make([]string, 51)
	manyStatuses := []string{"needs_you", "in_progress", "waiting", "planned", "needs_you"}
	for i := range manyBots {
		manyBots[i] = "bot-" + strings.Repeat("x", i%3) + string(rune('a'+i%26))
	}
	// Ensure the 51 bots are distinct.
	for i := range manyBots {
		manyBots[i] = "bot-" + strings.Repeat("x", i)
	}
	manyBotsJSON, _ := json.Marshal(manyBots)
	manyStatusesJSON, _ := json.Marshal(manyStatuses)

	listCases := map[string]string{
		"null":           `null`,
		"array":          `[]`,
		"string":         `"x"`,
		"not json":       `not json`,
		"unknown field":  `{"other":1}`,
		"bots string":    `{"bots":"a"}`,
		"bots number":    `{"bots":[1]}`,
		"bots null":      `{"bots":null}`,
		"bots empty":     `{"bots":[]}`,
		"bots too many":  `{"bots":` + string(manyBotsJSON) + `}`,
		"bots empty id":  `{"bots":[""]}`,
		"bots duplicate": `{"bots":["a","A"]}`,
		"statuses type":  `{"statuses":"needs_you"}`,
		"statuses null":  `{"statuses":null}`,
		"statuses empty": `{"statuses":[]}`,
		"status unknown": `{"statuses":["done"]}`,
		"status dup":     `{"statuses":["needs_you","needs_you"]}`,
		"statuses many":  `{"statuses":` + string(manyStatusesJSON) + `}`,
		"closed type":    `{"closed_since":123}`,
		"closed bad":     `{"closed_since":"yesterday"}`,
		"closed null":    `{"closed_since":null}`,
		"limit":          `{"limit":5}`,
	}
	for name, raw := range listCases {
		if _, err := ParseListItems(json.RawMessage(raw)); err == nil {
			t.Errorf("list_items %s: expected an error for %s", name, raw)
		}
	}
}

func TestBuildListItemsResultFitsBudgetAndTruncatesLaterBots(t *testing.T) {
	makeItem := func(number int, title string) ItemView {
		return ProjectItem(orca.Item{Number: number, Title: title, Status: "needs_you"})
	}
	bots := []ListBot{
		{Bot: "bot-1", Name: "One", OK: true, Items: []ItemView{
			makeItem(1, strings.Repeat("a", 300)),
			makeItem(2, strings.Repeat("a", 300)),
		}},
		{Bot: "bot-2", Name: "Two", OK: true, Items: make([]ItemView, 0)},
		{Bot: "bot-3", Name: "Three", OK: true, Items: []ItemView{makeItem(30, "last")}},
	}
	for i := range 20 {
		bots[1].Items = append(bots[1].Items, makeItem(10+i, strings.Repeat("b", 20000)))
	}
	result := BuildListItemsResult(FormatTime(time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)), bots)
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) > MaxResultBytes {
		t.Fatalf("encoded result = %d bytes, over budget %d", len(raw), MaxResultBytes)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "list_items: 3 bot(s) read, 0 failed" {
		t.Fatalf("content = %+v", result.Content)
	}
	structured := result.StructuredContent.(ListItemsResult)
	if structured.ReadAt != "2026-12-24T01:00:00.000Z" {
		t.Fatalf("read_at = %q", structured.ReadAt)
	}
	first, cut, last := structured.Bots[0], structured.Bots[1], structured.Bots[2]
	if len(first.Items) != 2 || first.Truncated {
		t.Fatalf("first bot = %d items truncated=%v", len(first.Items), first.Truncated)
	}
	if len(cut.Items) == 0 || len(cut.Items) >= 20 || !cut.Truncated {
		t.Fatalf("bot cut mid-list = %d items truncated=%v", len(cut.Items), cut.Truncated)
	}
	for i, item := range cut.Items {
		if item.Number != 10+i {
			t.Fatalf("cut items order broken at %d: %d", i, item.Number)
		}
	}
	if len(last.Items) != 0 || !last.Truncated {
		t.Fatalf("later bot must be empty and truncated: %d items truncated=%v", len(last.Items), last.Truncated)
	}
}

func TestFailureResultShape(t *testing.T) {
	result := Failure("orca_timeout", "the CLI did not answer")
	view := decodeMap(t, result)
	if view["isError"] != true {
		t.Fatalf("isError missing: %v", view)
	}
	content := view["content"].([]any)[0].(map[string]any)
	if content["type"] != "text" || content["text"] != "the CLI did not answer" {
		t.Fatalf("content = %v", content)
	}
	errorView := view["structuredContent"].(map[string]any)["error"].(map[string]any)
	if errorView["code"] != "orca_timeout" || errorView["message"] != "the CLI did not answer" {
		t.Fatalf("error = %v", errorView)
	}
	success := decodeMap(t, Success("list_items: 0 bot(s) read, 0 failed", ListItemsResult{ReadAt: "t", Bots: []ListBot{}}))
	if _, has := success["isError"]; has {
		t.Fatalf("a successful result must not set isError: %v", success)
	}
	failedBot := decodeMap(t, BuildListItemsResult("t", []ListBot{{
		Bot: "b", Name: "B", OK: false,
		Error: &ToolError{Code: "orca_failed", Message: "refused"},
		Items: []ItemView{},
	}}))
	entry := failedBot["structuredContent"].(map[string]any)["bots"].([]any)[0].(map[string]any)
	if entry["ok"] != false || entry["error"].(map[string]any)["code"] != "orca_failed" {
		t.Fatalf("failed bot entry = %v", entry)
	}
	if items, ok := entry["items"].([]any); !ok || len(items) != 0 {
		t.Fatalf("failed bot items must be []: %v", entry["items"])
	}
}

func TestParseListItemsWorkerWaits(t *testing.T) {
	for raw, want := range map[string]bool{`{}`: false, `{"worker_waits":false}`: false, `{"worker_waits":true}`: true} {
		args, err := ParseListItems(json.RawMessage(raw))
		if err != nil || args.WorkerWaits != want {
			t.Fatalf("%s: worker_waits = %v, %v", raw, args.WorkerWaits, err)
		}
	}
	if _, err := ParseListItems(json.RawMessage(`{"worker_waits":"yes"}`)); err == nil {
		t.Fatal("a worker_waits that is not a boolean must be refused")
	}
}
