package device

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/approval"
	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/decisions"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// pendingAuth keeps every request pending, so nothing is ever sent here; the
// executor's behaviour is covered in package decisions.
type pendingAuth struct {
	mu  sync.Mutex
	ops map[string]approval.Operation
}

func (a *pendingAuth) Create(_ context.Context, id string, op approval.Operation) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ops[id] = op
	return "https://approval.example.invalid/approval/" + id, nil
}
func (a *pendingAuth) Result(context.Context, string) (approval.State, error) {
	return approval.State{Status: approval.Pending}, nil
}
func (a *pendingAuth) Complete(context.Context, string, string) error { return nil }

type sendNothing struct{ *fakeItems }

func (sendNothing) SendDetailed(context.Context, orca.SendRequest) (orca.SendResult, error) {
	return orca.SendResult{}, fmt.Errorf("nothing may be sent in these tests")
}

func decideItems() *fakeItems {
	items := &fakeItems{}
	items.list = func(_ context.Context, bot orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
		if bot.ID != itemsBotA {
			return orca.ItemPage{}, nil
		}
		return orca.ItemPage{Items: []orca.Item{{
			Number: 12, Title: "Rotate", Status: "needs_you",
			Question: &orca.ItemQuestion{EventID: "e100", Decisions: []orca.ItemDecision{{
				Question: "Merge now?", Replies: []orca.ItemReply{{Label: "Merge", Recommended: true}, {Label: "Wait"}},
			}}},
		}}}, nil
	}
	return items
}

func newDecideDevice(t *testing.T) (*Device, *pendingAuth) {
	t.Helper()
	items := decideItems()
	auth := &pendingAuth{ops: map[string]approval.Operation{}}
	svc, err := decisions.New(decisions.Options{
		Path: filepath.Join(t.TempDir(), decisions.FileName), Auth: auth, Orca: sendNothing{items},
		Approver: "owner-subject", PollInterval: time.Hour,
		Resolve: func(_ context.Context, id string) (orca.Bot, error) { return orca.Bot{ID: id, Name: "Developer"}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); svc.Wait() })
	svc.Start(ctx)
	bots := []orca.Bot{{ID: itemsBotA, Name: "Developer"}}
	resolver := agents.New(func(context.Context) ([]orca.Bot, error) { return bots, nil }, time.Hour)
	d, err := New(Options{Resolver: resolver, Delivery: testDelivery{}, Items: items, Decisions: svc})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Hello(context.Background()); err != nil {
		t.Fatal(err)
	}
	return d, auth
}

func decideFrame(callID, requestID, args string) contract.Inbound {
	frame := callFrame(callID, tools.ToolDecide, args)
	frame.Caller = "cf:duet/duet"
	frame.RequestID = requestID
	return frame
}

func decisionArgs(choice string) string {
	return fmt.Sprintf(`{"decisions":[{"bot":%q,"item":12,"question_event":"e100","answers":[{"ask":0,"choices":[%q]}]}]}`, itemsBotA, choice)
}

func TestHelloDeclaresDecideOnlyWithAgentAuth(t *testing.T) {
	d, _ := newDecideDevice(t)
	hello, _ := d.Hello(context.Background())
	if len(hello.Tools) != 4 || !strings.Contains(string(hello.Tools[3]), `"name": "decide"`) {
		t.Fatalf("tools = %d", len(hello.Tools))
	}
	plain := newItemsDevice(t, &fakeItems{}, orca.Bot{ID: itemsBotA, Name: "Developer"})
	hello, _ = plain.Hello(context.Background())
	if len(hello.Tools) != 3 {
		t.Fatalf("without Agent Auth tools = %d, want 3", len(hello.Tools))
	}
	if result := plain.ToolCall(context.Background(), decideFrame("tc_1", "", decisionArgs("Merge"))); result.Error == nil || result.Error.Code != "unknown_tool" {
		t.Fatalf("decide without Agent Auth = %+v", result)
	}
}

func TestDecideFreezesTheCheckedDecisionsAndTheCaller(t *testing.T) {
	d, auth := newDecideDevice(t)
	result := d.ToolCall(context.Background(), decideFrame("tc_1", "req-1", decisionArgs("Wait")))
	isError, sub := decodeStructured[submitted](t, result)
	if isError || sub.ApprovalID == "" || !strings.HasSuffix(sub.ApprovalURL, sub.ApprovalID) || sub.ExpiresAt == "" ||
		len(sub.Decisions) != 1 || sub.Decisions[0].Answers[0].Question != "Merge now?" || sub.Decisions[0].Answers[0].Choices[0] != "Wait" {
		t.Fatalf("submitted = %+v (%s)", sub, result.Result)
	}
	auth.mu.Lock()
	op := auth.ops[sub.ApprovalID]
	auth.mu.Unlock()
	input, err := tools.ParseInput(op.Input)
	if err != nil || op.Tool != "orca.decide" || op.Approver != "owner-subject" || input.Caller != "cf:duet/duet" || input.Decisions[0].Item != 12 {
		t.Fatalf("frozen operation = %+v (%v)", op, err)
	}

	again := d.ToolCall(context.Background(), decideFrame("tc_2", "req-1", decisionArgs("Wait")))
	if _, repeat := decodeStructured[submitted](t, again); repeat.ApprovalID != sub.ApprovalID {
		t.Fatalf("a retried first call must return the same approval: %+v", repeat)
	}

	other := d.ToolCall(context.Background(), decideFrame("tc_3", "req-2", decisionArgs("Merge")))
	isError, refused := decodeStructured[struct {
		Error tools.ToolError `json:"error"`
	}](t, other)
	if !isError || refused.Error.Code != "already_decided" || refused.Error.ApprovalID != sub.ApprovalID {
		t.Fatalf("second decision = %+v", refused)
	}

	status := d.ToolCall(context.Background(), decideFrame("tc_4", "", fmt.Sprintf(`{"approval_id":%q}`, sub.ApprovalID)))
	if _, view := decodeStructured[decisions.StatusView](t, status); view.Status != decisions.Pending || view.ApprovalURL != sub.ApprovalURL {
		t.Fatalf("status = %+v", view)
	}

	listed := d.ToolCall(context.Background(), callFrame("tc_5", "list_items", fmt.Sprintf(`{"bots":[%q]}`, itemsBotA)))
	_, list := decodeStructured[tools.ListItemsResult](t, listed)
	q := list.Bots[0].Items[0].Question
	if q == nil || q.Decision == nil || q.Decision.Status != "pending" || q.Decision.ApprovalID != sub.ApprovalID || q.Decision.ApprovalURL != sub.ApprovalURL {
		t.Fatalf("question = %+v", q)
	}
}

func TestDecideRefusesWhatTheLiveItemDoesNotAsk(t *testing.T) {
	d, _ := newDecideDevice(t)
	invalid := d.ToolCall(context.Background(), decideFrame("tc_1", "", decisionArgs("Ship")))
	if invalid.OK || invalid.Error == nil || invalid.Error.Code != "invalid_arguments" || !strings.Contains(invalid.Error.Message, "not an option") {
		t.Fatalf("invalid choice = %+v", invalid)
	}
	stale := d.ToolCall(context.Background(), decideFrame("tc_2", "",
		fmt.Sprintf(`{"decisions":[{"bot":%q,"item":12,"question_event":"e099","answers":[{"ask":0,"choices":["Merge"]}]}]}`, itemsBotA)))
	isError, refused := decodeStructured[struct {
		Error tools.ToolError `json:"error"`
	}](t, stale)
	if !isError || refused.Error.Code != "stale" {
		t.Fatalf("stale = %+v", refused)
	}
	unknown := d.ToolCall(context.Background(), decideFrame("tc_3", "",
		`{"decisions":[{"bot":"00000000-0000-4000-8000-000000000099","item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge"]}]}]}`))
	if unknown.Error == nil || unknown.Error.Code != "invalid_arguments" {
		t.Fatalf("undeclared bot = %+v", unknown)
	}
	missing := d.ToolCall(context.Background(), decideFrame("tc_4", "", `{"approval_id":"1798121199920-0123456789abcdef0123456789abcdef"}`))
	if isError, notFound := decodeStructured[struct {
		Error tools.ToolError `json:"error"`
	}](t, missing); !isError || notFound.Error.Code != "not_found" {
		t.Fatalf("unknown approval = %+v", notFound)
	}
}
