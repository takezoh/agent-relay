package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/agents"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

const (
	itemsBotA = "00000000-0000-4000-8000-000000000011"
	itemsBotB = "00000000-0000-4000-8000-000000000012"
	itemsBotC = "00000000-0000-4000-8000-000000000013"
)

type testDelivery struct{}

func (testDelivery) Deliver(context.Context, Delivery) (Receipt, error) {
	return Receipt{}, nil
}

type fakeItems struct {
	mu      sync.Mutex
	lists   []listCall
	shows   []showCall
	workers []workerCall
	list    func(ctx context.Context, bot orca.Bot, statuses []string, limit int) (orca.ItemPage, error)
	show    func(ctx context.Context, bot orca.Bot, number int, after string) (orca.ItemDetail, error)
	worker  func(ctx context.Context, bot orca.Bot, dispatch string) (orca.Worker, error)
}

type listCall struct {
	bot      string
	statuses []string
	limit    int
}

type showCall struct {
	bot    string
	number int
	after  string
}

type workerCall struct {
	bot      string
	dispatch string
}

func (f *fakeItems) ItemList(ctx context.Context, bot orca.Bot, statuses []string, limit int) (orca.ItemPage, error) {
	f.mu.Lock()
	f.lists = append(f.lists, listCall{bot: bot.ID, statuses: append([]string(nil), statuses...), limit: limit})
	f.mu.Unlock()
	if f.list != nil {
		return f.list(ctx, bot, statuses, limit)
	}
	return orca.ItemPage{}, nil
}

func (f *fakeItems) ItemShow(ctx context.Context, bot orca.Bot, number int, after string) (orca.ItemDetail, error) {
	f.mu.Lock()
	f.shows = append(f.shows, showCall{bot: bot.ID, number: number, after: after})
	f.mu.Unlock()
	if f.show != nil {
		return f.show(ctx, bot, number, after)
	}
	return orca.ItemDetail{}, nil
}

func (f *fakeItems) WorkerShow(ctx context.Context, bot orca.Bot, dispatch string) (orca.Worker, error) {
	f.mu.Lock()
	f.workers = append(f.workers, workerCall{bot: bot.ID, dispatch: dispatch})
	f.mu.Unlock()
	if f.worker != nil {
		return f.worker(ctx, bot, dispatch)
	}
	return orca.Worker{}, nil
}

func (f *fakeItems) listCalls() []listCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]listCall(nil), f.lists...)
}

func newItemsDevice(t *testing.T, items ItemsPort, bots ...orca.Bot) *Device {
	t.Helper()
	resolver := agents.New(func(context.Context) ([]orca.Bot, error) { return bots, nil }, time.Hour)
	d, err := New(Options{Resolver: resolver, Delivery: testDelivery{}, Items: items})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Hello(context.Background()); err != nil {
		t.Fatalf("hello: %v", err)
	}
	return d
}

func callFrame(callID, tool, args string) contract.Inbound {
	return contract.Inbound{Type: contract.TypeToolCall, CallID: callID, Tool: tool, Arguments: json.RawMessage(args)}
}

func decodeStructured[T any](t *testing.T, result contract.ToolResult) (isError bool, structured T) {
	t.Helper()
	if !result.OK || result.Error != nil {
		t.Fatalf("expected ok tool_result, got %+v", result)
	}
	var wrapper struct {
		IsError           bool `json:"isError"`
		StructuredContent T    `json:"structuredContent"`
	}
	if err := json.Unmarshal(result.Result, &wrapper); err != nil {
		t.Fatalf("CallToolResult: %v (%s)", err, result.Result)
	}
	return wrapper.IsError, wrapper.StructuredContent
}

func TestUndeclaredBotIsInvalidArguments(t *testing.T) {
	items := &fakeItems{}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	unknown := "00000000-0000-4000-8000-000000000099"
	for _, frame := range []contract.Inbound{
		callFrame("tc_1", "list_items", fmt.Sprintf(`{"bots":[%q]}`, unknown)),
		callFrame("tc_2", "get_item", fmt.Sprintf(`{"bot":%q,"item":1}`, unknown)),
		callFrame("tc_3", "get_worker", fmt.Sprintf(`{"bot":%q,"dispatch":"ctx_1"}`, unknown)),
	} {
		result := d.ToolCall(context.Background(), frame)
		if result.OK || result.Error == nil || result.Error.Code != "invalid_arguments" || !strings.Contains(result.Error.Message, unknown) {
			t.Fatalf("%s: result = %+v, want invalid_arguments naming %s", frame.Tool, result, unknown)
		}
	}
}

func TestOneBotsListFailureDoesNotFailTheOthers(t *testing.T) {
	items := &fakeItems{}
	items.list = func(_ context.Context, bot orca.Bot, _ []string, _ int) (orca.ItemPage, error) {
		switch bot.ID {
		case itemsBotB:
			return orca.ItemPage{}, errors.New("paired server offline")
		case itemsBotC:
			return orca.ItemPage{}, fmt.Errorf("orca bot item list: %w", orca.ErrTimeout)
		default:
			return orca.ItemPage{Items: []orca.Item{{Number: 1, Title: "Rotate", Status: "needs_you"}}}, nil
		}
	}
	bots := []orca.Bot{
		{ID: itemsBotA, Name: "Developer"},
		{ID: itemsBotB, Name: "QA"},
		{ID: itemsBotC, Name: "Coach"},
	}
	d := newItemsDevice(t, items, bots...)
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items",
		fmt.Sprintf(`{"bots":[%q,%q,%q]}`, itemsBotA, itemsBotB, itemsBotC)))
	isError, structured := decodeStructured[tools.ListItemsResult](t, result)
	if isError || len(structured.Bots) != 3 {
		t.Fatalf("result = %+v", structured)
	}
	if !structured.Bots[0].OK || len(structured.Bots[0].Items) != 1 || structured.Bots[0].Items[0].Title != "Rotate" {
		t.Fatalf("first bot = %+v", structured.Bots[0])
	}
	if structured.Bots[1].OK || structured.Bots[1].Error == nil || structured.Bots[1].Error.Code != "orca_failed" ||
		!strings.Contains(structured.Bots[1].Error.Message, "offline") || len(structured.Bots[1].Items) != 0 {
		t.Fatalf("second bot = %+v", structured.Bots[1])
	}
	if structured.Bots[2].OK || structured.Bots[2].Error == nil || structured.Bots[2].Error.Code != "orca_timeout" {
		t.Fatalf("third bot = %+v", structured.Bots[2])
	}
	var wrapper struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(result.Result, &wrapper)
	if len(wrapper.Content) != 1 || wrapper.Content[0].Text != "list_items: 1 bot(s) read, 2 failed" {
		t.Fatalf("content = %+v", wrapper.Content)
	}
	for _, call := range items.listCalls() {
		if call.limit != 50 || len(call.statuses) != 4 || call.statuses[0] != "needs_you" {
			t.Fatalf("default list call = %+v", call)
		}
	}
}

func TestClosedSinceKeepsOnlyItemsClosedAtOrAfterIt(t *testing.T) {
	threshold := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	thresholdMS := threshold.UnixMilli()
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
		if len(statuses) == 1 && statuses[0] == "needs_you" {
			return orca.ItemPage{Items: []orca.Item{{Number: 1, Title: "Open", Status: "needs_you"}}}, nil
		}
		if len(statuses) == 2 && statuses[0] == "done" && statuses[1] == "canceled" {
			before := thresholdMS - 1
			at := thresholdMS
			after := thresholdMS + 3600_000
			return orca.ItemPage{
				NextCursor: "more",
				Items: []orca.Item{
					{Number: 2, Title: "Before", Status: "done", ClosedAt: &before},
					{Number: 3, Title: "At", Status: "done", ClosedAt: &at},
					{Number: 4, Title: "After", Status: "canceled", ClosedAt: &after},
					{Number: 5, Title: "No time", Status: "canceled", ClosedAt: nil},
				},
			}, nil
		}
		t.Fatalf("unexpected statuses %v", statuses)
		return orca.ItemPage{}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items",
		fmt.Sprintf(`{"statuses":["needs_you"],"closed_since":%q,"limit":7}`, threshold.Format(time.RFC3339))))
	isError, structured := decodeStructured[tools.ListItemsResult](t, result)
	if isError || len(structured.Bots) != 1 {
		t.Fatalf("result = %+v", structured)
	}
	bot := structured.Bots[0]
	if !bot.OK || !bot.Truncated {
		t.Fatalf("bot = %+v", bot)
	}
	var numbers []int
	for _, item := range bot.Items {
		numbers = append(numbers, item.Number)
	}
	if fmt.Sprint(numbers) != "[1 3 4]" {
		t.Fatalf("items = %v, want [1 3 4]", numbers)
	}
	calls := items.listCalls()
	if len(calls) != 2 || calls[0].limit != 7 || calls[1].limit != 7 {
		t.Fatalf("list calls = %+v", calls)
	}
}

func TestClosedPageEndingBeforeClosedSinceIsNotTruncated(t *testing.T) {
	threshold := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	thresholdMS := threshold.UnixMilli()
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
		if len(statuses) == 1 {
			return orca.ItemPage{}, nil
		}
		newer := thresholdMS + 3600_000
		newest := thresholdMS + 7200_000
		before := thresholdMS - 1
		return orca.ItemPage{
			NextCursor: "more",
			Items: []orca.Item{
				{Number: 3, Status: "done", ClosedAt: &newest, UpdatedAt: &newest, LastActivityAt: &newest},
				{Number: 4, Status: "canceled", ClosedAt: &newer, UpdatedAt: &newer, LastActivityAt: &newer},
				{Number: 5, Status: "done", ClosedAt: &before, UpdatedAt: &before, LastActivityAt: &before},
			},
		}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items",
		fmt.Sprintf(`{"statuses":["needs_you"],"closed_since":%q}`, threshold.Format(time.RFC3339))))
	isError, structured := decodeStructured[tools.ListItemsResult](t, result)
	if isError || len(structured.Bots) != 1 {
		t.Fatalf("result = %+v", structured)
	}
	bot := structured.Bots[0]
	if !bot.OK || bot.Truncated {
		t.Fatalf("bot = %+v, want truncated=false", bot)
	}
	var numbers []int
	for _, item := range bot.Items {
		numbers = append(numbers, item.Number)
	}
	if fmt.Sprint(numbers) != "[3 4]" {
		t.Fatalf("items = %v, want [3 4]", numbers)
	}
}

// Orca lists newest change first, not newest close first. An old closed item
// that changed after closed_since can end a full page while the next page
// still holds an item closed after closed_since, so the bot is cut.
func TestClosedPageEndingWithARecentlyChangedOldItemIsTruncated(t *testing.T) {
	since := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *int64 { ms := since.Add(d).UnixMilli(); return &ms }
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
		if len(statuses) == 1 {
			return orca.ItemPage{}, nil
		}
		return orca.ItemPage{
			NextCursor: "more",
			Items: []orca.Item{
				{Number: 1, Status: "done", ClosedAt: at(time.Hour), UpdatedAt: at(2 * time.Hour)},
				{Number: 2, Status: "done", ClosedAt: at(-240 * time.Hour), UpdatedAt: at(90 * time.Minute)},
			},
		}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items",
		fmt.Sprintf(`{"statuses":["needs_you"],"closed_since":%q,"limit":2}`, since.Format(time.RFC3339))))
	_, structured := decodeStructured[tools.ListItemsResult](t, result)
	bot := structured.Bots[0]
	if !bot.OK || !bot.Truncated || len(bot.Items) != 1 || bot.Items[0].Number != 1 {
		t.Fatalf("bot = %+v, want item 1 kept and truncated=true", bot)
	}
}

// The order may follow lastActivityAt instead of updatedAt; the latest of the
// last item's times bounds every later item's close either way.
func TestClosedPageEndingWithARecentActivityIsTruncated(t *testing.T) {
	since := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *int64 { ms := since.Add(d).UnixMilli(); return &ms }
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
		if len(statuses) == 1 {
			return orca.ItemPage{}, nil
		}
		return orca.ItemPage{
			NextCursor: "more",
			Items: []orca.Item{
				{Number: 2, Status: "done", ClosedAt: at(-240 * time.Hour), UpdatedAt: at(-240 * time.Hour), LastActivityAt: at(time.Minute)},
			},
		}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items",
		fmt.Sprintf(`{"statuses":["needs_you"],"closed_since":%q}`, since.Format(time.RFC3339))))
	_, structured := decodeStructured[tools.ListItemsResult](t, result)
	if bot := structured.Bots[0]; !bot.Truncated || len(bot.Items) != 0 {
		t.Fatalf("bot = %+v, want no item and truncated=true", bot)
	}
}

func TestClosedNextCursorWithoutKeptItemsIsNotTruncated(t *testing.T) {
	threshold := time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC)
	old := threshold.Add(-time.Hour).UnixMilli()
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
		if len(statuses) == 1 {
			return orca.ItemPage{}, nil
		}
		return orca.ItemPage{NextCursor: "more", Items: []orca.Item{{Number: 2, Status: "done", ClosedAt: &old}}}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items",
		fmt.Sprintf(`{"statuses":["needs_you"],"closed_since":%q}`, threshold.Format(time.RFC3339))))
	_, structured := decodeStructured[tools.ListItemsResult](t, result)
	if structured.Bots[0].Truncated || len(structured.Bots[0].Items) != 0 {
		t.Fatalf("bot = %+v", structured.Bots[0])
	}
}

func TestGetItemForAnotherBotsItemIsNotFound(t *testing.T) {
	items := &fakeItems{}
	items.show = func(_ context.Context, _ orca.Bot, number int, _ string) (orca.ItemDetail, error) {
		return orca.ItemDetail{
			Item: orca.Item{
				Number: number, Title: "Other bot's item", Status: "needs_you",
				Owner: &orca.ItemActor{BotID: itemsBotB, Name: "QA"},
			},
		}, nil
	}
	d := newItemsDevice(t, items,
		orca.Bot{ID: itemsBotA, Name: "Developer"},
		orca.Bot{ID: itemsBotB, Name: "QA"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "get_item", fmt.Sprintf(`{"bot":%q,"item":12}`, itemsBotA)))
	isError, structured := decodeStructured[struct {
		Error tools.ToolError `json:"error"`
	}](t, result)
	if !isError || structured.Error.Code != "not_found" || !strings.Contains(structured.Error.Message, "12") {
		t.Fatalf("result isError=%v structured=%+v (%s)", isError, structured, result.Result)
	}
	shows := items.shows
	if len(shows) != 1 || shows[0].bot != itemsBotA || shows[0].number != 12 {
		t.Fatalf("show calls = %+v", shows)
	}
}

func TestGetItemProjectsDescriptionAndCapsEvents(t *testing.T) {
	items := &fakeItems{}
	items.show = func(_ context.Context, _ orca.Bot, number int, after string) (orca.ItemDetail, error) {
		if number != 12 || after != "e100" {
			t.Fatalf("show args number=%d after=%q", number, after)
		}
		events := make([]orca.ItemEvent, 51)
		for i := range events {
			events[i] = orca.ItemEvent{ID: fmt.Sprintf("e%d", i), Kind: "made", Actor: orca.ItemActor{Kind: "bot", BotID: itemsBotA}, At: 1798115625341, Data: json.RawMessage(`{"k":"v"}`)}
		}
		return orca.ItemDetail{
			Item: orca.Item{
				Number: 12, Title: "Rotate", Status: "needs_you", Description: "long markdown",
				Owner: &orca.ItemActor{BotID: itemsBotA}, CreatedAt: int64Ptr(1798000000000),
			},
			Events: events,
		}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "get_item", fmt.Sprintf(`{"bot":%q,"item":12,"after_event":"e100"}`, itemsBotA)))
	isError, structured := decodeStructured[tools.GetItemResult](t, result)
	if isError || structured.Bot != itemsBotA || structured.Item.Description != "long markdown" ||
		len(structured.Events) != 50 || !structured.EventsTruncated {
		t.Fatalf("structured = %+v (isError=%v)", structured, isError)
	}
}

func TestGetWorkerProjectsAndTimesOut(t *testing.T) {
	items := &fakeItems{}
	items.worker = func(_ context.Context, bot orca.Bot, dispatch string) (orca.Worker, error) {
		if dispatch == "ctx_timeout" {
			return orca.Worker{}, fmt.Errorf("orca orchestration worker-show: %w", orca.ErrTimeout)
		}
		return orca.Worker{
			DispatchID: dispatch, State: "ready", Stage: "input_accepted",
			Liveness: "live", AgentState: "blocked",
		}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "get_worker",
		fmt.Sprintf(`{"bot":%q,"dispatch":"ctx_0000000000a1"}`, itemsBotA)))
	_, structured := decodeStructured[tools.GetWorkerResult](t, result)
	if structured.Bot != itemsBotA || structured.Dispatch != "ctx_0000000000a1" || structured.State != "ready" ||
		structured.Activity != "blocked" || structured.WaitingOnHuman != "yes" {
		t.Fatalf("worker = %+v", structured)
	}
	timedOut := d.ToolCall(context.Background(), callFrame("tc_2", "get_worker",
		fmt.Sprintf(`{"bot":%q,"dispatch":"ctx_timeout"}`, itemsBotA)))
	isError, failure := decodeStructured[struct {
		Error tools.ToolError `json:"error"`
	}](t, timedOut)
	if !isError || failure.Error.Code != "orca_timeout" {
		t.Fatalf("timeout result isError=%v %+v", isError, failure)
	}
}

func TestUnknownToolIsRefused(t *testing.T) {
	d := newItemsDevice(t, &fakeItems{}, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result := d.ToolCall(context.Background(), callFrame("tc_1", "delete_item", `{}`))
	if result.OK || result.Error == nil || result.Error.Code != "unknown_tool" || !strings.Contains(result.Error.Message, "delete_item") {
		t.Fatalf("result = %+v", result)
	}
	noItems := newItemsDevice(t, nil, orca.Bot{ID: itemsBotA, Name: "Developer"})
	result = noItems.ToolCall(context.Background(), callFrame("tc_2", "list_items", `{}`))
	if result.OK || result.Error == nil || result.Error.Code != "unknown_tool" {
		t.Fatalf("no-Items result = %+v", result)
	}
}

func TestListItemsReadsAtMostFourBotsAtOnce(t *testing.T) {
	bots := make([]orca.Bot, 6)
	for i := range bots {
		bots[i] = orca.Bot{ID: fmt.Sprintf("00000000-0000-4000-8000-0000000001%02d", i), Name: fmt.Sprintf("Bot%d", i)}
	}
	entered := make(chan struct{}, 6)
	release := make(chan struct{})
	var mu sync.Mutex
	active, maxActive := 0, 0
	items := &fakeItems{}
	items.list = func(ctx context.Context, bot orca.Bot, _ []string, _ int) (orca.ItemPage, error) {
		mu.Lock()
		active++
		if active > maxActive {
			maxActive = active
		}
		mu.Unlock()
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		mu.Lock()
		active--
		mu.Unlock()
		return orca.ItemPage{}, nil
	}
	d := newItemsDevice(t, items, bots...)
	done := make(chan contract.ToolResult, 1)
	go func() {
		done <- d.ToolCall(context.Background(), callFrame("tc_1", "list_items", `{}`))
	}()
	for range 4 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("four bots did not start")
		}
	}
	select {
	case <-entered:
		t.Fatal("a fifth bot started while four were reading")
	case <-time.After(60 * time.Millisecond):
	}
	close(release)
	select {
	case result := <-done:
		if !result.OK {
			t.Fatalf("result = %+v", result)
		}
	case <-time.After(time.Second):
		t.Fatal("list_items did not finish")
	}
	mu.Lock()
	gotMax := maxActive
	mu.Unlock()
	if gotMax != 4 {
		t.Fatalf("max concurrent bot reads = %d, want 4", gotMax)
	}
	if calls := items.listCalls(); len(calls) != 6 {
		t.Fatalf("list calls = %d, want 6", len(calls))
	}
}

func int64Ptr(v int64) *int64 { return &v }

// list_items with worker_waits reads each running worker once and says
// whether it waits on a human, by Orca's rule; without it no worker is read.
func TestListItemsWorkerWaits(t *testing.T) {
	working := func(dispatch string) orca.ItemLink {
		return orca.ItemLink{Kind: "dispatch", Ref: dispatch, State: "working"}
	}
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, _ []string, _ int) (orca.ItemPage, error) {
		return orca.ItemPage{Items: []orca.Item{
			{Number: 1, Title: "A", Status: "in_progress", Links: []orca.ItemLink{working("ctx_blocked"), {Kind: "dispatch", Ref: "ctx_done", State: "completed"}}},
			{Number: 2, Title: "B", Status: "waiting", Links: []orca.ItemLink{working("ctx_blocked")}},
			{Number: 3, Title: "C", Status: "in_progress", Links: []orca.ItemLink{working("ctx_working"), working("ctx_broken")}},
		}}, nil
	}
	items.worker = func(_ context.Context, _ orca.Bot, dispatch string) (orca.Worker, error) {
		switch dispatch {
		case "ctx_blocked":
			return orca.Worker{DispatchID: dispatch, Liveness: "live", AgentState: "blocked"}, nil
		case "ctx_working":
			return orca.Worker{DispatchID: dispatch, Liveness: "live", AgentState: "working"}, nil
		}
		return orca.Worker{}, fmt.Errorf("orca orchestration worker-show: %w", orca.ErrTimeout)
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	type workers struct {
		Bots []struct {
			Items []struct {
				Workers []tools.WorkerView `json:"workers"`
			} `json:"items"`
		} `json:"bots"`
	}
	waits := func(result contract.ToolResult) [][]string {
		_, got := decodeStructured[workers](t, result)
		out := [][]string{}
		for _, item := range got.Bots[0].Items {
			row := []string{}
			for _, worker := range item.Workers {
				row = append(row, worker.Dispatch+"="+worker.WaitingOnHuman)
			}
			out = append(out, row)
		}
		return out
	}
	got := waits(d.ToolCall(context.Background(), callFrame("tc_1", "list_items", `{"worker_waits":true}`)))
	want := [][]string{{"ctx_blocked=yes", "ctx_done="}, {"ctx_blocked=yes"}, {"ctx_working=no", "ctx_broken=unknown"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("waits = %v, want %v", got, want)
	}
	if calls := len(items.workerCalls()); calls != 3 {
		t.Fatalf("worker reads = %d, want 3 (one per running dispatch)", calls)
	}

	plain := waits(d.ToolCall(context.Background(), callFrame("tc_2", "list_items", `{}`)))
	if fmt.Sprint(plain) != fmt.Sprint([][]string{{"ctx_blocked=", "ctx_done="}, {"ctx_blocked="}, {"ctx_working=", "ctx_broken="}}) || len(items.workerCalls()) != 3 {
		t.Fatalf("without worker_waits: %v after %d reads", plain, len(items.workerCalls()))
	}

	// Too close to the call's deadline, no read starts: every running worker is unknown.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	late := waits(d.ToolCall(ctx, callFrame("tc_3", "list_items", `{"worker_waits":true}`)))
	if fmt.Sprint(late) != fmt.Sprint([][]string{{"ctx_blocked=unknown", "ctx_done="}, {"ctx_blocked=unknown"}, {"ctx_working=unknown", "ctx_broken=unknown"}}) || len(items.workerCalls()) != 3 {
		t.Fatalf("near the deadline: %v after %d reads", late, len(items.workerCalls()))
	}
}

func (f *fakeItems) workerCalls() []workerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]workerCall(nil), f.workers...)
}

// worker_waits reads only dispatch ids get_worker accepts, and every read
// ends workerWaitMargin before the call's deadline, so the answer leaves in
// time even when Orca hangs.
func TestListItemsWorkerWaitsStaysInsideTheCall(t *testing.T) {
	items := &fakeItems{}
	items.list = func(_ context.Context, _ orca.Bot, _ []string, _ int) (orca.ItemPage, error) {
		return orca.ItemPage{Items: []orca.Item{{Number: 1, Title: "A", Status: "in_progress", Links: []orca.ItemLink{
			{Kind: "dispatch", Ref: "--environment=elsewhere", State: "working"},
			{Kind: "dispatch", Ref: "ctx_hangs", State: "working"},
		}}}}, nil
	}
	var deadlines []time.Time
	var mu sync.Mutex
	items.worker = func(ctx context.Context, _ orca.Bot, _ string) (orca.Worker, error) {
		deadline, _ := ctx.Deadline()
		mu.Lock()
		deadlines = append(deadlines, deadline)
		mu.Unlock()
		<-ctx.Done()
		return orca.Worker{}, ctx.Err()
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"})
	callDeadline := time.Now().Add(workerWaitMargin + 500*time.Millisecond)
	ctx, cancel := context.WithDeadline(context.Background(), callDeadline)
	defer cancel()
	result := d.ToolCall(ctx, callFrame("tc_1", "list_items", `{"worker_waits":true}`))
	answered := time.Now()
	_, got := decodeStructured[struct {
		Bots []struct {
			Items []struct {
				Workers []tools.WorkerView `json:"workers"`
			} `json:"items"`
		} `json:"bots"`
	}](t, result)
	waits := []string{}
	for _, worker := range got.Bots[0].Items[0].Workers {
		waits = append(waits, worker.Dispatch+"="+worker.WaitingOnHuman)
	}
	if fmt.Sprint(waits) != "[--environment=elsewhere=unknown ctx_hangs=unknown]" {
		t.Fatalf("waits = %v", waits)
	}
	if calls := items.workerCalls(); len(calls) != 1 || calls[0].dispatch != "ctx_hangs" {
		t.Fatalf("worker reads = %+v, want only ctx_hangs", calls)
	}
	if len(deadlines) != 1 || deadlines[0].After(callDeadline.Add(-workerWaitMargin)) {
		t.Fatalf("read deadline %v, want at most %v", deadlines, callDeadline.Add(-workerWaitMargin))
	}
	if answered.After(callDeadline) {
		t.Fatalf("answered %v after the call's deadline", answered.Sub(callDeadline))
	}
}

// A bot's workers are read as soon as its items are in, while a slower bot is
// still being listed: production lists a sandbox VM's bots through `sbx exec`,
// most of a second per call. Before, every worker waited for the last list.
func TestListItemsWorkerWaitsOverlapTheOtherBotsLists(t *testing.T) {
	items := &fakeItems{}
	items.list = func(_ context.Context, bot orca.Bot, _ []string, _ int) (orca.ItemPage, error) {
		if bot.ID == itemsBotA {
			time.Sleep(20 * time.Millisecond)
			return orca.ItemPage{Items: []orca.Item{{Number: 1, Title: "A", Status: "in_progress",
				Links: []orca.ItemLink{{Kind: "dispatch", Ref: "ctx_fast", State: "working"}}}}}, nil
		}
		time.Sleep(300 * time.Millisecond)
		return orca.ItemPage{}, nil
	}
	items.worker = func(_ context.Context, _ orca.Bot, dispatch string) (orca.Worker, error) {
		time.Sleep(200 * time.Millisecond)
		return orca.Worker{DispatchID: dispatch, Liveness: "live", AgentState: "blocked"}, nil
	}
	d := newItemsDevice(t, items, orca.Bot{ID: itemsBotA, Name: "Developer"}, orca.Bot{ID: itemsBotB, Name: "Coordinator"})
	started := time.Now()
	result := d.ToolCall(context.Background(), callFrame("tc_1", "list_items", `{"worker_waits":true}`))
	took := time.Since(started)
	_, got := decodeStructured[struct {
		Bots []struct {
			Items []struct {
				Workers []tools.WorkerView `json:"workers"`
			} `json:"items"`
		} `json:"bots"`
	}](t, result)
	if wait := got.Bots[0].Items[0].Workers[0].WaitingOnHuman; wait != "yes" {
		t.Fatalf("waiting_on_human = %q", wait)
	}
	// Overlapped: about max(20+200, 300) ms. One after the other: 300+200 ms.
	if took >= 450*time.Millisecond {
		t.Fatalf("list_items with worker_waits took %v: the worker read did not overlap the slower bot's list", took)
	}
}
