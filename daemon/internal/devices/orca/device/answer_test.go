package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/answers"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

const (
	briefingCaller = "ws:stub:agent-briefing/briefing"
	briefingKey    = "0123456789abcdef0123456789abcdef"
)

type answerOrca struct {
	*fakeItems
	mu    sync.Mutex
	sends []orca.SendRequest
}

func (o *answerOrca) SendDetailed(_ context.Context, req orca.SendRequest) (orca.SendResult, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.sends = append(o.sends, req)
	return orca.SendResult{MessageID: fmt.Sprintf("msg_%012d", len(o.sends))}, nil
}
func (o *answerOrca) sent() []orca.SendRequest {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]orca.SendRequest(nil), o.sends...)
}

func answerItems() *fakeItems {
	items := &fakeItems{}
	merge := func() []orca.ItemDecision {
		return []orca.ItemDecision{{Question: "Merge now?", Replies: []orca.ItemReply{{Label: "Merge", Recommended: true}, {Label: "Wait"}}}}
	}
	deploy := func() []orca.ItemDecision {
		return []orca.ItemDecision{{Question: "Deploy now?", Replies: []orca.ItemReply{{Label: "Yes", Recommended: true}, {Label: "No"}}}}
	}
	items.list = func(_ context.Context, bot orca.Bot, _ []string, _ int) (orca.ItemPage, error) {
		if bot.ID != itemsBotA {
			return orca.ItemPage{}, nil
		}
		return orca.ItemPage{Items: []orca.Item{
			{Number: 12, Title: "Rotate", Status: "needs_you", Question: &orca.ItemQuestion{EventID: "e100", Decisions: merge()}},
			{Number: 14, Title: "Deploy", Status: "needs_you", Question: &orca.ItemQuestion{EventID: "e140", Decisions: deploy()}},
		}}, nil
	}
	return items
}

type answerRig struct {
	d      *Device
	items  *fakeItems
	orca   *answerOrca
	svc    *answers.Service
	path   string
	caller string
}

func newAnswerRig(t *testing.T, caller string, withService bool) *answerRig {
	t.Helper()
	items := answerItems()
	o := &answerOrca{fakeItems: items}
	path := filepath.Join(t.TempDir(), answers.FileName)
	rig := &answerRig{items: items, orca: o, path: path, caller: caller}
	var svc *answers.Service
	if withService {
		var err error
		svc, err = answers.New(answers.Options{
			Path: path, Orca: o,
			PollInterval: time.Millisecond,
			Resolve: func(_ context.Context, id string) (orca.Bot, error) {
				return orca.Bot{ID: id, Name: "Developer"}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); svc.Wait() })
		svc.Start(ctx)
	}
	bots := []orca.Bot{{ID: itemsBotA, Name: "Developer"}}
	resolver := agents.New(func(context.Context) ([]orca.Bot, error) { return bots, nil }, time.Hour)
	d, err := New(Options{
		Resolver: resolver, Delivery: testDelivery{}, Items: items, Answers: svc, BriefingCaller: caller,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	rig.d, rig.svc = d, svc
	return rig
}

func answerFrame(callID, requestID, caller, args string) contract.Inbound {
	frame := callFrame(callID, tools.ToolAnswer, args)
	frame.Caller = caller
	frame.RequestID = requestID
	return frame
}

func answerArgs(item int, event, choice string) string {
	return fmt.Sprintf(`{"decisions":[{"bot":%q,"item":%d,"question_event":%q,"answers":[{"ask":0,"choices":[%q]}]}]}`, itemsBotA, item, event, choice)
}

func decodeAnswer(t *testing.T, result contract.ToolResult) (isError bool, status answers.SendStatus, toolErr tools.ToolError) {
	t.Helper()
	if !result.OK || result.Error != nil {
		t.Fatalf("expected an MCP tool result, got %+v", result)
	}
	var wrapper struct {
		IsError           bool            `json:"isError"`
		StructuredContent json.RawMessage `json:"structuredContent"`
	}
	if err := json.Unmarshal(result.Result, &wrapper); err != nil {
		t.Fatalf("CallToolResult: %v (%s)", err, result.Result)
	}
	if wrapper.IsError {
		var failure struct {
			Error tools.ToolError `json:"error"`
		}
		if err := json.Unmarshal(wrapper.StructuredContent, &failure); err != nil {
			t.Fatalf("error result: %v (%s)", err, wrapper.StructuredContent)
		}
		return true, answers.SendStatus{}, failure.Error
	}
	var out answers.SendStatus
	if err := json.Unmarshal(wrapper.StructuredContent, &out); err != nil {
		t.Fatalf("answer result: %v (%s)", err, wrapper.StructuredContent)
	}
	return false, out, tools.ToolError{}
}

func readBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAnswerRefusesOtherCallersBeforeReadingAnything(t *testing.T) {
	cases := []struct {
		name, setting, caller string
	}{
		{"host label differs", briefingCaller, "ws:stub:other/briefing"},
		{"agent id differs", briefingCaller, "ws:stub:agent-briefing/other"},
		{"duet MCP agent", briefingCaller, "cf:duet/duet"},
		{"empty setting", "", briefingCaller},
		{"empty caller", briefingCaller, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newAnswerRig(t, tc.setting, true)
			before := readBytes(t, rig.path)
			result := rig.d.ToolCall(context.Background(), answerFrame("tc_1", briefingKey, tc.caller, answerArgs(12, "e100", "Merge")))
			if result.OK || result.Error == nil || result.Error.Code != "forbidden" {
				t.Fatalf("result = %+v, want forbidden", result)
			}
			if calls := rig.items.listCalls(); len(calls) != 0 {
				t.Fatalf("Orca reads = %+v, want none", calls)
			}
			if after := readBytes(t, rig.path); string(after) != string(before) {
				t.Fatalf("the state file changed on a forbidden call:\n%s", after)
			}
		})
	}
}

func TestAnswerArgumentsAndRequestIDAreCheckedBeforeReading(t *testing.T) {
	rig := newAnswerRig(t, briefingCaller, true)
	before := readBytes(t, rig.path)
	cases := []struct {
		name, requestID, args string
	}{
		{"caller key in arguments", briefingKey, `{"caller":` + fmt.Sprintf("%q", briefingCaller) + `,"decisions":[{"bot":` + fmt.Sprintf("%q", itemsBotA) + `,"item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge"]}]}]}`},
		{"missing request_id", "", answerArgs(12, "e100", "Merge")},
		{"short request_id", "0123456789abcdef0123456789abcde", answerArgs(12, "e100", "Merge")},
		{"long request_id", "0123456789abcdef0123456789abcdef0", answerArgs(12, "e100", "Merge")},
		{"uppercase request_id", "0123456789ABCDEF0123456789abcdef", answerArgs(12, "e100", "Merge")},
		{"non-hex request_id", "zz23456789abcdef0123456789abcdef", answerArgs(12, "e100", "Merge")},
		{"spaced request_id", " 0123456789abcdef0123456789abcdef", answerArgs(12, "e100", "Merge")},
		{"shape error", briefingKey, `{"decisions":[]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result := rig.d.ToolCall(context.Background(), answerFrame("tc_1", tc.requestID, briefingCaller, tc.args))
			if result.OK || result.Error == nil || result.Error.Code != "invalid_arguments" {
				t.Fatalf("result = %+v, want invalid_arguments", result)
			}
		})
	}
	if calls := rig.items.listCalls(); len(calls) != 0 {
		t.Fatalf("Orca reads = %+v, want none", calls)
	}
	if after := readBytes(t, rig.path); string(after) != string(before) {
		t.Fatalf("the state file changed on an invalid call:\n%s", after)
	}
}

func TestAnswerWholeCallRefusalsAndStaleCard(t *testing.T) {
	t.Run("unknown bot", func(t *testing.T) {
		rig := newAnswerRig(t, briefingCaller, true)
		args := `{"decisions":[{"bot":"00000000-0000-4000-8000-000000000099","item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge"]}]}]}`
		result := rig.d.ToolCall(context.Background(), answerFrame("tc_1", briefingKey, briefingCaller, args))
		if result.OK || result.Error == nil || result.Error.Code != "invalid_arguments" || !strings.Contains(result.Error.Message, "unknown bot") {
			t.Fatalf("result = %+v", result)
		}
		if len(rig.items.listCalls()) != 0 || len(rig.orca.sent()) != 0 {
			t.Fatalf("reads = %d sends = %d, want none", len(rig.items.listCalls()), len(rig.orca.sent()))
		}
	})
	t.Run("invalid label", func(t *testing.T) {
		rig := newAnswerRig(t, briefingCaller, true)
		result := rig.d.ToolCall(context.Background(), answerFrame("tc_1", briefingKey, briefingCaller, answerArgs(12, "e100", "Ship")))
		if result.OK || result.Error == nil || result.Error.Code != "invalid_arguments" || !strings.Contains(result.Error.Message, "not an option") {
			t.Fatalf("result = %+v", result)
		}
		if len(rig.orca.sent()) != 0 {
			t.Fatalf("sends = %+v, want none", rig.orca.sent())
		}
		_, found, release, err := rig.svc.Begin(briefingKey, nil)
		if found || err != nil {
			t.Fatalf("an invalid call must reserve nothing: found=%v err=%v", found, err)
		}
		release()
	})
	t.Run("wrong ask count", func(t *testing.T) {
		rig := newAnswerRig(t, briefingCaller, true)
		args := fmt.Sprintf(`{"decisions":[{"bot":%q,"item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge"]},{"ask":1,"choices":["Wait"]}]}]}`, itemsBotA)
		result := rig.d.ToolCall(context.Background(), answerFrame("tc_1", briefingKey, briefingCaller, args))
		if result.OK || result.Error == nil || result.Error.Code != "invalid_arguments" || !strings.Contains(result.Error.Message, "each of the 1 asks") {
			t.Fatalf("result = %+v", result)
		}
		if len(rig.orca.sent()) != 0 {
			t.Fatalf("sends = %+v, want none", rig.orca.sent())
		}
	})
	t.Run("changed event on one card and a good card", func(t *testing.T) {
		rig := newAnswerRig(t, briefingCaller, true)
		args := fmt.Sprintf(`{"decisions":[{"bot":%q,"item":14,"question_event":"e099","answers":[{"ask":0,"choices":["Yes"]}]},{"bot":%q,"item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge"]}]}]}`, itemsBotA, itemsBotA)
		frame := answerFrame("tc_1", briefingKey, briefingCaller, args)
		result := rig.d.ToolCall(context.Background(), frame)
		isError, status, toolErr := decodeAnswer(t, result)
		if isError {
			t.Fatalf("answer failed: %+v", toolErr)
		}
		if status.Status != answers.Sending || len(status.Results) != 1 || status.Results[0].Item != 14 || status.Results[0].Outcome != answers.OutcomeStale {
			t.Fatalf("first answer = %+v", status)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			repeat := rig.d.ToolCall(context.Background(), frame)
			isError, status, toolErr = decodeAnswer(t, repeat)
			if isError {
				t.Fatalf("repeat failed: %+v", toolErr)
			}
			if status.Status == answers.Completed {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("answer did not complete: %+v", status)
			}
			time.Sleep(time.Millisecond)
		}
		sends := rig.orca.sent()
		if len(sends) != 1 || sends[0].Item != 12 || !strings.HasSuffix(sends[0].Body, "The owner chose this answer on Agent Briefing's screen.\n") {
			t.Fatalf("sends = %+v", sends)
		}
		outcomes := map[int]string{}
		for _, r := range status.Results {
			outcomes[r.Item] = r.Outcome
		}
		if len(status.Results) != 2 || outcomes[12] != answers.OutcomeSent || outcomes[14] != answers.OutcomeStale {
			t.Fatalf("completed results = %+v", status.Results)
		}
	})
}

// A first call that cannot read Orca has made no record and still holds its
// request_id, so nothing was sent under it: it says so (not_sent), and the
// same request_id sends once when Orca can be read again.
func TestAnswerSaysNotSentWhenOrcaCannotBeRead(t *testing.T) {
	rig := newAnswerRig(t, briefingCaller, true)
	readable := rig.items.list
	rig.items.list = func(context.Context, orca.Bot, []string, int) (orca.ItemPage, error) {
		return orca.ItemPage{}, errors.New("orca is not readable")
	}
	frame := answerFrame("tc_1", briefingKey, briefingCaller, answerArgs(12, "e100", "Merge"))
	isError, _, toolErr := decodeAnswer(t, rig.d.ToolCall(context.Background(), frame))
	if !isError || toolErr.Code != "not_sent" || !strings.Contains(toolErr.Message, "Nothing was sent") || !strings.Contains(toolErr.Message, "orca is not readable") {
		t.Fatalf("unreadable Orca = isError %v, %+v", isError, toolErr)
	}
	if len(rig.orca.sent()) != 0 {
		t.Fatalf("sends = %+v, want none", rig.orca.sent())
	}
	if raw, err := os.ReadFile(rig.path); err == nil && strings.Contains(string(raw), "direct-"+briefingKey) {
		t.Fatalf("the state file holds a record after not_sent:\n%s", raw)
	}

	rig.items.list = readable
	isError, status, toolErr := decodeAnswer(t, rig.d.ToolCall(context.Background(), answerFrame("tc_2", briefingKey, briefingCaller, answerArgs(12, "e100", "Merge"))))
	if isError || (status.Status != answers.Sending && status.Status != answers.Completed) {
		t.Fatalf("retry after Orca came back = isError %v %+v %+v", isError, status, toolErr)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(rig.orca.sent()) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(rig.orca.sent()); got != 1 {
		t.Fatalf("sends after the retry = %d, want 1", got)
	}
}

func TestAnswerIsDeclaredOnlyWithABriefingCaller(t *testing.T) {
	names := func(d *Device) []string {
		hello, err := d.Hello(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(hello.Tools))
		for _, raw := range hello.Tools {
			var entry struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(raw, &entry); err != nil {
				t.Fatal(err)
			}
			out = append(out, entry.Name)
		}
		return out
	}
	with := newAnswerRig(t, briefingCaller, true)
	if got := strings.Join(names(with.d), ","); got != "list_items,get_item,get_worker,answer" {
		t.Fatalf("with a briefing caller tools = %s", got)
	}
	withoutSetting := newAnswerRig(t, "", true)
	if got := strings.Join(names(withoutSetting.d), ","); got != "list_items,get_item,get_worker" {
		t.Fatalf("without a briefing caller tools = %s", got)
	}
	withoutService := newAnswerRig(t, briefingCaller, false)
	if got := strings.Join(names(withoutService.d), ","); got != "list_items,get_item,get_worker" {
		t.Fatalf("without the answer service tools = %s", got)
	}
	if result := withoutService.d.ToolCall(context.Background(), answerFrame("tc_1", briefingKey, briefingCaller, answerArgs(12, "e100", "Merge"))); result.OK || result.Error == nil || result.Error.Code != "unknown_tool" {
		t.Fatalf("answer without the service = %+v, want unknown_tool", result)
	}
}
