package answers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

const (
	botA   = "00000000-0000-4000-8000-000000000011"
	botB   = "00000000-0000-4000-8000-000000000012"
	caller = "ws:stub:agent-briefing/briefing"
	key1   = "0123456789abcdef0123456789abcdef"
	key2   = "1123456789abcdef0123456789abcdef"
)

// clock is the test's now; executors read it for the read give-up.
type clock struct{ ms atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.ms.Store(time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC).UnixMilli())
	return c
}
func (c *clock) Now() time.Time          { return time.UnixMilli(c.ms.Load()) }
func (c *clock) Advance(d time.Duration) { c.ms.Add(d.Milliseconds()) }

type fakeOrca struct {
	mu       sync.Mutex
	items    map[string][]orca.Item
	sends    []orca.SendRequest
	attempts []orca.SendRequest
	sendErr  error
	// errs answer the first sends in order before sendErr or success.
	errs []error
	hold chan struct{} // when set, a send waits for it
	// honorCtx makes a held send give up with the context's error, as a CLI
	// call killed by a stopping daemon does.
	honorCtx bool
	// listErr makes a bot's item list fail (its server offline).
	listErr map[string]error
	// replayByKey records every attempt but returns the first message id for a
	// repeated IdempotencyKey without recording a second send, as Orca does.
	replayByKey bool
}

func (f *fakeOrca) setListErr(bot string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr == nil {
		f.listErr = map[string]error{}
	}
	f.listErr[bot] = err
}

func (f *fakeOrca) ItemList(_ context.Context, bot orca.Bot, statuses []string, _ int) (orca.ItemPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.listErr[strings.ToLower(bot.ID)]; err != nil {
		return orca.ItemPage{}, err
	}
	var page orca.ItemPage
	for _, item := range f.items[strings.ToLower(bot.ID)] {
		for _, status := range statuses {
			if item.Status == status {
				page.Items = append(page.Items, item)
			}
		}
	}
	return page, nil
}

func (f *fakeOrca) SendDetailed(ctx context.Context, req orca.SendRequest) (orca.SendResult, error) {
	if f.hold != nil {
		if f.honorCtx {
			select {
			case <-f.hold:
			case <-ctx.Done():
				return orca.SendResult{}, ctx.Err()
			}
		} else {
			<-f.hold
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, req)
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		return orca.SendResult{}, err
	}
	if f.sendErr != nil {
		return orca.SendResult{}, f.sendErr
	}
	if f.replayByKey {
		for i, prev := range f.sends {
			if prev.IdempotencyKey == req.IdempotencyKey {
				return orca.SendResult{MessageID: fmt.Sprintf("msg_%012d", i+1)}, nil
			}
		}
	}
	f.sends = append(f.sends, req)
	return orca.SendResult{MessageID: fmt.Sprintf("msg_%012d", len(f.sends))}, nil
}

func (f *fakeOrca) sent() []orca.SendRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]orca.SendRequest(nil), f.sends...)
}

func (f *fakeOrca) attemptsMade() []orca.SendRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]orca.SendRequest(nil), f.attempts...)
}

func (f *fakeOrca) setStatus(bot string, number int, status string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, item := range f.items[bot] {
		if item.Number == number {
			f.items[bot][i].Status = status
		}
	}
}

func needsYou(number int, event string) orca.Item {
	return orca.Item{Number: number, Title: fmt.Sprintf("Item %d", number), Status: "needs_you", Question: &orca.ItemQuestion{
		EventID: event,
		Decisions: []orca.ItemDecision{{Question: "Go ahead?", Replies: []orca.ItemReply{
			{Label: "Yes", Recommended: true}, {Label: "No"},
		}}},
	}}
}

type harness struct {
	t     *testing.T
	path  string
	clock *clock
	orca  *fakeOrca
	svc   *Service
	stop  context.CancelFunc
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, path: filepath.Join(t.TempDir(), FileName), clock: newClock()}
	h.orca = &fakeOrca{items: map[string][]orca.Item{
		botA: {needsYou(12, "e100"), needsYou(14, "e140")},
		botB: {needsYou(13, "e130")},
	}}
	h.restart()
	return h
}

// restart builds a new service from the same state file, as a daemon restart
// does, after stopping the previous one's executors.
func (h *harness) restart() {
	h.t.Helper()
	if h.stop != nil {
		h.stop()
		h.svc.Wait()
	}
	svc, err := New(Options{
		Path: h.path, Orca: h.orca,
		Resolve: func(_ context.Context, id string) (orca.Bot, error) {
			return orca.Bot{ID: id, Name: "Bot " + id[len(id)-2:]}, nil
		},
		PollInterval: 2 * time.Millisecond, Now: h.clock.Now,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.t.Cleanup(func() { cancel(); svc.Wait() })
	h.svc, h.stop = svc, cancel
	svc.Start(ctx)
}

func decision(bot string, item int, event string, choice string) tools.Decision {
	return tools.Decision{Bot: bot, BotName: "Bot " + bot[len(bot)-2:], Item: item, Title: fmt.Sprintf("Item %d", item), QuestionEvent: event,
		Answers: []tools.Answer{{Ask: 0, Question: "Go ahead?", Choices: []string{choice}}}}
}

func request(ds ...tools.Decision) []tools.DecisionArg {
	out := make([]tools.DecisionArg, 0, len(ds))
	for _, d := range ds {
		arg := tools.DecisionArg{Bot: d.Bot, Item: d.Item, QuestionEvent: d.QuestionEvent}
		for _, a := range d.Answers {
			arg.Answers = append(arg.Answers, tools.AnswerArg{Ask: a.Ask, Choices: a.Choices})
		}
		out = append(out, arg)
	}
	return out
}

// send runs a first call as the device does: claim the request_id (or get the
// repeat), then submit and release the claim.
func (h *harness) send(requestID string, args []tools.DecisionArg, checked []tools.Decision, stale []Result) (SendStatus, error) {
	h.t.Helper()
	status, found, release, err := h.svc.Begin(requestID, args)
	if found || err != nil {
		return status, err
	}
	defer release()
	return h.svc.Submit(caller, requestID, checked, stale)
}

// repeat asks for request_id's record; a claim it takes is released.
func (h *harness) repeat(requestID string, args []tools.DecisionArg) (SendStatus, bool, error) {
	h.t.Helper()
	status, found, release, err := h.svc.Begin(requestID, args)
	if release != nil {
		release()
	}
	return status, found, err
}

func (h *harness) snapshot(id string) (SendStatus, bool) {
	h.svc.mu.Lock()
	defer h.svc.mu.Unlock()
	r, ok := h.svc.records[id]
	if !ok {
		return SendStatus{}, false
	}
	return SendStatus{Status: r.Status, Results: append([]Result{}, r.Results...)}, true
}

func (h *harness) waitStatus(id string, want Status) SendStatus {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		view, ok := h.snapshot(id)
		if ok && view.Status == want {
			return view
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("record %s is %+v, want %s", id, view, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// waitAttempted waits until the executor has persisted the Attempted mark,
// under the service lock, so a test can stop it or read the state file
// without racing the first send.
func (h *harness) waitAttempted(id string) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.svc.mu.Lock()
		r := h.svc.records[id]
		marked := r != nil && len(r.Attempted) > 0
		h.svc.mu.Unlock()
		if marked {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("send %s never marked attempted", id)
		}
		time.Sleep(time.Millisecond)
	}
}

func readState(t *testing.T, path string) stateFile {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var file stateFile
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file
}

func writeState(t *testing.T, path string, file stateFile) {
	t.Helper()
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func refused() error {
	return &orca.SendError{Outcome: orca.OutcomeRefused, Reason: orca.ReasonNotFound, Message: "orca refused"}
}

func unknownOutcome() error {
	return &orca.SendError{Outcome: orca.OutcomeUnknown, Reason: orca.ReasonTimeout, Message: "orca CLI did not answer"}
}

// A send is written before it runs, sent once with the screen's last line and
// a retry key derived from the record, and then holds its question.
func TestASendIsWrittenFirstSentOnceAndHoldsTheQuestion(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	d := decision(botA, 12, "e100", "Yes")
	st, err := h.send(key1, request(d), []tools.Decision{d}, nil)
	if err != nil || st.Status != Sending || len(st.Results) != 0 {
		t.Fatalf("first call = %+v %v", st, err)
	}
	id := "direct-" + key1
	h.waitAttempted(id)
	file := readState(t, h.path)
	if len(file.Records) != 1 || file.Records[0].ID != id || file.Records[0].Status != Sending {
		t.Fatalf("the record must be written before the send: %+v", file.Records)
	}
	close(h.orca.hold)
	h.orca.hold = nil
	view := h.waitStatus(id, Completed)
	sends := h.orca.sent()
	if len(sends) != 1 || len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent || view.Results[0].MessageID != "msg_000000000001" {
		t.Fatalf("sends = %+v results = %+v", sends, view.Results)
	}
	if sends[0].Item != 12 || sends[0].IdempotencyKey != "orca.decide/"+id+"/"+botA+"/12" ||
		!strings.HasSuffix(sends[0].Body, "The owner chose this answer on Agent Briefing's screen.\n") {
		t.Fatalf("send = %+v", sends[0])
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != OutcomeSent || q.Open() {
		t.Fatalf("question = %+v, want sent and closed", q)
	}
	other := decision(botA, 12, "e100", "No")
	st, err = h.send(key2, request(other), []tools.Decision{other}, nil)
	if err != nil || st.Status != Completed || len(st.Results) != 1 || st.Results[0].Outcome != OutcomeFailed ||
		!strings.Contains(st.Results[0].Error, "already has an answer being sent or sent") {
		t.Fatalf("a second answer to a sent question = %+v %v", st, err)
	}
	if len(h.orca.sent()) != 1 {
		t.Fatalf("sends = %d, want 1", len(h.orca.sent()))
	}
}

// The live check runs right before the send: a question that moved on is
// stale, and nothing is sent.
func TestAQuestionThatChangedBeforeTheSendIsStale(t *testing.T) {
	h := newHarness(t)
	h.orca.setStatus(botA, 12, "in_progress")
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	view := h.waitStatus("direct-"+key1, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeStale || len(h.orca.sent()) != 0 {
		t.Fatalf("results = %+v sends = %d", view.Results, len(h.orca.sent()))
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || !q.Open() {
		t.Fatalf("question = %+v, want open", q)
	}
}

// A repeat with the same request_id reads the record, never sends, and works
// after a restart too.
func TestARepeatReadsTheRecordAlsoAfterARestart(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	h.waitStatus("direct-"+key1, Completed)
	for _, restart := range []bool{false, true} {
		if restart {
			h.restart()
		}
		st, found, err := h.repeat(key1, request(d))
		if !found || err != nil || st.Status != Completed || len(st.Results) != 1 || st.Results[0].Outcome != OutcomeSent {
			t.Fatalf("repeat (restart %v) = %+v found=%v err=%v", restart, st, found, err)
		}
	}
	if len(h.orca.sent()) != 1 {
		t.Fatalf("a repeat sent again: %d sends", len(h.orca.sent()))
	}
}

func TestARepeatWithOtherDecisionsIsRefused(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	h.waitStatus("direct-"+key1, Completed)
	if _, found, err := h.repeat(key1, request(decision(botA, 14, "e140", "Yes"))); !found || !errors.Is(err, ErrMismatch) {
		t.Fatalf("other decision repeat = found=%v err=%v", found, err)
	}
	if _, _, err := h.repeat(key1, request(decision(botA, 12, "e099", "Yes"))); !errors.Is(err, ErrMismatch) {
		t.Fatalf("changed event repeat = %v", err)
	}

	// A pre-filled stale card is matched by bot and item (its event is not
	// stored in the record); the sent decision still needs its exact event.
	good := decision(botA, 12, "e100", "Yes")
	args := []tools.DecisionArg{request(good)[0],
		{Bot: botA, Item: 14, QuestionEvent: "e099", Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}}}
	h2 := newHarness(t)
	stale := Result{Bot: botA, Item: 14, Outcome: OutcomeStale, Error: "item 14 of Bot 11 now asks a different question"}
	if _, err := h2.send(key2, args, []tools.Decision{good}, []Result{stale}); err != nil {
		t.Fatal(err)
	}
	h2.waitStatus("direct-"+key2, Completed)
	otherEvent := append([]tools.DecisionArg(nil), args...)
	otherEvent[1].QuestionEvent = "e140"
	if _, found, err := h2.repeat(key2, otherEvent); !found || err != nil {
		t.Fatalf("a pre-filled card matches by bot and item: found=%v err=%v", found, err)
	}
	if _, _, err := h2.repeat(key2, request(good)); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a repeat missing the pre-filled card must be refused: %v", err)
	}
}

// A first call holds its request_id until it releases it: a second first call
// is refused meanwhile, and a call that released without submitting left no
// record, so the next one starts afresh. This is what lets the device say
// that a first call which could not read Orca sent nothing.
func TestAClaimKeepsOtherFirstCallsOut(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	_, found, release, err := h.svc.Begin(key1, request(d))
	if found || err != nil || release == nil {
		t.Fatalf("first claim: found=%v err=%v", found, err)
	}
	if _, found, second, err := h.svc.Begin(key1, request(d)); found || second != nil || !errors.Is(err, ErrInFlight) {
		t.Fatalf("second first call while claimed: found=%v err=%v", found, err)
	}
	release()
	if file := readState(t, h.path); len(file.Records) != 0 || len(h.orca.sent()) != 0 {
		t.Fatalf("a released claim left %d record(s) and %d send(s)", len(file.Records), len(h.orca.sent()))
	}
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatalf("a later first call: %v", err)
	}
	h.waitStatus("direct-"+key1, Completed)
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
}

func TestTwoFirstCallsAtOnceMakeOneRecord(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	var wg sync.WaitGroup
	errs := make([]error, 8)
	stats := make([]SendStatus, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stats[i], errs[i] = h.send(key1, request(d), []tools.Decision{d}, nil)
		}(i)
	}
	wg.Wait()
	accepted := 0
	for i, err := range errs {
		if errors.Is(err, ErrInFlight) {
			continue
		}
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		if stats[i].Status != Sending && stats[i].Status != Completed {
			t.Fatalf("call %d status = %q", i, stats[i].Status)
		}
		accepted++
	}
	if accepted == 0 {
		t.Fatal("no call made or read the record")
	}
	h.waitStatus("direct-"+key1, Completed)
	if file := readState(t, h.path); len(file.Records) != 1 {
		t.Fatalf("state has %d records, want one", len(file.Records))
	}
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
}

func TestNothingSendableMakesNoRecord(t *testing.T) {
	h := newHarness(t)
	stale := Result{Bot: botA, Item: 12, Outcome: OutcomeStale, Error: "item 12 of Bot 11 now asks a different question"}
	args := []tools.DecisionArg{{Bot: botA, Item: 12, QuestionEvent: "e099", Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}}}
	st, err := h.send(key1, args, nil, []Result{stale})
	if err != nil || st.Status != Completed || len(st.Results) != 1 || st.Results[0].Outcome != OutcomeStale {
		t.Fatalf("stale-only batch = %+v %v", st, err)
	}
	if _, found, err := h.repeat(key1, args); found || err != nil {
		t.Fatalf("a stale-only batch must make no record: found=%v err=%v", found, err)
	}

	// A held-only batch makes no record either.
	held := decision(botB, 13, "e130", "Yes")
	if _, err := h.send(key2, request(held), []tools.Decision{held}, nil); err != nil {
		t.Fatal(err)
	}
	h.waitStatus("direct-"+key2, Completed)
	again := decision(botB, 13, "e130", "No")
	st, err = h.send("2223456789abcdef0123456789abcdef", request(again), []tools.Decision{again}, nil)
	if err != nil || st.Status != Completed || len(st.Results) != 1 || st.Results[0].Outcome != OutcomeFailed {
		t.Fatalf("held-only batch = %+v %v", st, err)
	}
	if file := readState(t, h.path); len(file.Records) != 1 {
		t.Fatalf("state records = %d, want the first send only", len(file.Records))
	}
}

// A daemon killed after Orca took the send and before the outcome was written
// resumes with the same retry key, and Orca replays the first delivery.
func TestARestartWhileSendingResendsWithTheSameKey(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	h.orca.replayByKey = true
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	id := "direct-" + key1
	h.waitAttempted(id)
	h.stop()
	close(h.orca.hold)
	h.svc.Wait()
	file := readState(t, h.path)
	for _, r := range file.Records {
		if r.ID == id {
			r.Status, r.Results = Sending, nil
		}
	}
	writeState(t, h.path, file)
	if before := h.orca.sent(); len(before) != 1 {
		t.Fatalf("first delivery = %+v", before)
	}
	h.orca.hold = nil
	h.restart()
	view := h.waitStatus(id, Completed)
	attempts := h.orca.attemptsMade()
	if len(h.orca.sent()) != 1 || len(attempts) < 2 || attempts[len(attempts)-1].IdempotencyKey != attempts[0].IdempotencyKey {
		t.Fatalf("attempts = %+v sends = %+v", attempts, h.orca.sent())
	}
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent || view.Results[0].MessageID != "msg_000000000001" {
		t.Fatalf("results = %+v", view.Results)
	}
}

// A send started before a crash that the resumed run cannot confirm is
// unknown, never failed or stale, and nothing more is sent.
func TestAnAttemptedSendCutShortIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*harness)
		error  string
	}{
		{"question moved", func(h *harness) { h.orca.setStatus(botA, 12, "in_progress") }, ""},
		{"Orca refused", func(h *harness) { h.orca.sendErr = refused() }, "refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.orca.hold = make(chan struct{})
			h.orca.honorCtx = true
			d := decision(botA, 12, "e100", "Yes")
			if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
				t.Fatal(err)
			}
			id := "direct-" + key1
			h.waitAttempted(id)
			h.stop()
			h.svc.Wait()
			h.orca.hold, h.orca.honorCtx = nil, false
			tc.change(h)
			h.restart()
			view := h.waitStatus(id, Completed)
			if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown || len(h.orca.sent()) != 0 {
				t.Fatalf("results = %+v sends = %+v", view.Results, h.orca.sent())
			}
			if tc.error != "" && !strings.Contains(view.Results[0].Error, tc.error) {
				t.Fatalf("result error = %q, want %q", view.Results[0].Error, tc.error)
			}
			if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != OutcomeUnknown || q.Open() {
				t.Fatalf("question = %+v, want unknown and closed", q)
			}
		})
	}
}

// A daemon stopping mid-send records nothing for that send: the resumed
// executor sends again with the same key.
func TestAStopMidSendRecordsNothing(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	h.orca.honorCtx = true
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	id := "direct-" + key1
	h.waitAttempted(id)
	h.stop()
	h.svc.Wait()
	if view, _ := h.snapshot(id); len(view.Results) != 0 || view.Status != Sending {
		t.Fatalf("after the stop = %+v, want sending with no result", view)
	}
	h.orca.hold, h.orca.honorCtx = nil, false
	h.restart()
	view := h.waitStatus(id, Completed)
	if sends := h.orca.sent(); len(sends) != 1 || len(view.Results) != 1 {
		t.Fatalf("sends = %+v results = %+v", sends, view.Results)
	}
}

// A refused send reached nobody, so the question opens again.
func TestAFailedSendOpensTheQuestion(t *testing.T) {
	h := newHarness(t)
	h.orca.sendErr = refused()
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	view := h.waitStatus("direct-"+key1, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeFailed || !strings.Contains(view.Results[0].Error, "refused") {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || !q.Open() {
		t.Fatalf("question = %+v", q)
	}
}

// A send whose outcome is unknown is repeated with the same retry key, so
// Orca replays a send it already took instead of delivering it twice.
func TestAnUnknownSendIsRepeatedWithTheSameKey(t *testing.T) {
	h := newHarness(t)
	h.orca.errs = []error{unknownOutcome(), unknownOutcome()}
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	view := h.waitStatus("direct-"+key1, Completed)
	attempts := h.orca.attemptsMade()
	if len(attempts) != 3 || attempts[0].IdempotencyKey != attempts[2].IdempotencyKey {
		t.Fatalf("attempts = %+v", attempts)
	}
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("results = %+v", view.Results)
	}
}

// A send that stays unknown may have reached the bot: the question stays
// closed.
func TestASendThatStaysUnknownKeepsTheQuestionClosed(t *testing.T) {
	h := newHarness(t)
	h.orca.sendErr = unknownOutcome()
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	view := h.waitStatus("direct-"+key1, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != OutcomeUnknown || q.Open() {
		t.Fatalf("question = %+v, want closed", q)
	}
	other := decision(botA, 12, "e100", "No")
	if st, _ := h.send(key2, request(other), []tools.Decision{other}, nil); len(st.Results) != 1 || st.Results[0].Outcome != OutcomeFailed {
		t.Fatalf("a second answer must be refused: %+v", st)
	}
}

// A refusal after an unknown attempt does not prove the first one never
// arrived: the question stays closed.
func TestARefusalAfterAnUnknownSendStaysUnknown(t *testing.T) {
	h := newHarness(t)
	h.orca.errs = []error{unknownOutcome(), refused()}
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	view := h.waitStatus("direct-"+key1, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Open() {
		t.Fatalf("question = %+v, want closed", q)
	}
}

// A bot Orca cannot read does not use the send up: the readable bot's decision
// goes at once, the other waits (still held and shown as sending) and is sent,
// after the same live check, once Orca can be read again.
func TestAnUnreadableBotWaits(t *testing.T) {
	h := newHarness(t)
	h.orca.setListErr(botB, errors.New("paired server offline"))
	a, b := decision(botA, 12, "e100", "Yes"), decision(botB, 13, "e130", "No")
	if _, err := h.send(key1, request(a, b), []tools.Decision{a, b}, nil); err != nil {
		t.Fatal(err)
	}
	id := "direct-" + key1
	deadline := time.Now().Add(3 * time.Second)
	for len(h.orca.sent()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // several retries of B's read
	view, _ := h.snapshot(id)
	if view.Status != Sending || len(view.Results) != 1 || view.Results[0].Bot != botA || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("while B is unreadable = %+v", view)
	}
	if q := h.svc.QuestionDecision(botB, 13, "e130"); q == nil || q.Status != "sending" || q.Open() {
		t.Fatalf("B's question while waiting = %+v, want sending and closed", q)
	}
	h.orca.setListErr(botB, nil)
	view = h.waitStatus(id, Completed)
	if len(view.Results) != 2 || len(h.orca.sent()) != 2 {
		t.Fatalf("after B recovered = %+v, %d sends", view.Results, len(h.orca.sent()))
	}
}

// The live check still runs right before the late send: an item answered in
// Orca during the outage is stale, and nothing is sent for it.
func TestAWaitingDecisionIsCheckedAgainWhenOrcaCanBeRead(t *testing.T) {
	h := newHarness(t)
	h.orca.setListErr(botB, errors.New("paired server offline"))
	d := decision(botB, 13, "e130", "No")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	h.orca.setStatus(botB, 13, "in_progress")
	h.orca.setListErr(botB, nil)
	view := h.waitStatus("direct-"+key1, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeStale || len(h.orca.sent()) != 0 {
		t.Fatalf("results = %+v sends = %d", view.Results, len(h.orca.sent()))
	}
}

// A bot that stays unreadable for a day gets a failed outcome, so the record
// completes and the question opens again.
func TestABotUnreadableForADayFails(t *testing.T) {
	h := newHarness(t)
	h.orca.setListErr(botB, errors.New("paired server offline"))
	d := decision(botB, 13, "e130", "No")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(readGiveUp)
	view := h.waitStatus("direct-"+key1, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeFailed || !strings.Contains(view.Results[0].Error, "offline") {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botB, 13, "e130"); q == nil || !q.Open() {
		t.Fatalf("question = %+v, want open", q)
	}
}

func TestAnUnreadableStateFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Options{Path: path, Orca: &fakeOrca{},
		Resolve: func(context.Context, string) (orca.Bot, error) { return orca.Bot{}, nil }})
	if err == nil || !strings.Contains(err.Error(), "not readable") {
		t.Fatalf("New = %v", err)
	}
}

func TestFinishedRecordsArePrunedAfterTheRetention(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h.send(key1, request(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	h.waitStatus("direct-"+key1, Completed)
	h.clock.Advance(Retention + time.Minute)
	h.restart()
	if _, found, err := h.repeat(key1, request(d)); found || err != nil {
		t.Fatalf("repeat after retention = found=%v err=%v, want gone", found, err)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q != nil {
		t.Fatalf("question = %+v, want no record", q)
	}
}

// A state file an older relayd wrote holds records of other kinds next to send
// records. A record that sent nothing is dropped; one sent keeps its question
// closed; one still sending that is not a send record is closed without
// sending; a send record still sending is resumed with its retry key.
func TestAnOlderStateFileStartsAndNothingIsSentAgain(t *testing.T) {
	h := newHarness(t)
	h.stop()
	h.svc.Wait()
	input := func(ds ...tools.Decision) string {
		raw, _ := json.Marshal(tools.Input{Caller: "cf:duet/duet", Decisions: ds})
		return string(raw)
	}
	q := func(s string) string { raw, _ := json.Marshal(s); return string(raw) }
	created := h.clock.Now().Add(-time.Hour).UnixMilli()
	older := fmt.Sprintf(`{
  "approvals": [
    {"approval_id": "1798000000001-00000000000000000000000000000001", "approval_url": "https://approval.example.invalid/a/1", "created_at": %[1]d, "expires_at": %[1]d, "updated_at": %[1]d, "caller": "cf:duet/duet", "input": %[2]s, "status": "pending"},
    {"approval_id": "1798000000002-00000000000000000000000000000002", "approval_url": "https://approval.example.invalid/a/2", "created_at": %[1]d, "expires_at": %[1]d, "updated_at": %[1]d, "caller": "cf:duet/duet", "input": %[2]s, "status": "expired"},
    {"approval_id": "1798000000003-00000000000000000000000000000003", "approval_url": "https://approval.example.invalid/a/3", "created_at": %[1]d, "expires_at": %[1]d, "updated_at": %[1]d, "caller": "cf:duet/duet", "input": %[3]s, "status": "completed", "operation": {"tool": "orca.decide", "input": %[3]s}, "results": [{"bot": %[5]q, "item": 14, "outcome": "sent", "message_id": "msg_old"}], "reported": true},
    {"approval_id": "1798000000004-00000000000000000000000000000004", "approval_url": "https://approval.example.invalid/a/4", "created_at": %[1]d, "expires_at": %[1]d, "updated_at": %[1]d, "caller": "cf:duet/duet", "input": %[4]s, "status": "sending", "operation": {"tool": "orca.decide", "input": %[4]s}, "attempted": ["%[6]s/13"]},
    {"approval_id": "direct-%[7]s", "approval_url": "", "created_at": %[1]d, "expires_at": %[1]d, "updated_at": %[1]d, "caller": "ws:stub:agent-briefing/briefing", "input": %[8]s, "status": "sending", "operation": {"tool": "orca.answer", "input": %[8]s}, "reported": true}
  ],
  "requests": [{"key": "cf:duet/duet\u0000req-1", "approval_id": "1798000000001-00000000000000000000000000000001", "at": %[1]d}]
}`, created,
		q(input(decision(botB, 13, "e130", "Yes"))),
		q(input(decision(botA, 14, "e140", "Yes"))),
		q(input(decision(botB, 13, "e130", "No"))),
		botA, botB, key1,
		q(input(decision(botA, 12, "e100", "Yes"))))
	if err := os.WriteFile(h.path, []byte(older), 0o600); err != nil {
		t.Fatal(err)
	}
	h.orca.replayByKey = true
	h.restart()

	// The send record resumes and is sent once with its retry key.
	view := h.waitStatus("direct-"+key1, Completed)
	sends := h.orca.sent()
	if len(sends) != 1 || sends[0].Item != 12 || sends[0].IdempotencyKey != "orca.decide/direct-"+key1+"/"+botA+"/12" ||
		len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("resumed send = %+v results = %+v", sends, view.Results)
	}
	// The record still sending that is not a send record is closed, unknown, and never sent.
	if closed, ok := h.snapshot("1798000000004-00000000000000000000000000000004"); !ok || closed.Status != Completed ||
		len(closed.Results) != 1 || closed.Results[0].Outcome != OutcomeUnknown {
		t.Fatalf("closed record = %+v ok=%v", closed, ok)
	}
	if q := h.svc.QuestionDecision(botB, 13, "e130"); q == nil || q.Status != OutcomeUnknown || q.Open() {
		t.Fatalf("question 13 = %+v, want unknown and closed", q)
	}
	// The sent record keeps its question closed.
	if q := h.svc.QuestionDecision(botA, 14, "e140"); q == nil || q.Status != OutcomeSent || q.Open() {
		t.Fatalf("question 14 = %+v, want sent and closed", q)
	}
	again := decision(botA, 14, "e140", "No")
	if st, _ := h.send(key2, request(again), []tools.Decision{again}, nil); len(st.Results) != 1 || st.Results[0].Outcome != OutcomeFailed {
		t.Fatalf("an answer to a question sent before = %+v", st)
	}
	// Records that sent nothing are gone, and the file keeps only the rest.
	ids := map[string]bool{}
	for _, r := range readState(t, h.path).Records {
		ids[r.ID] = true
	}
	if ids["1798000000001-00000000000000000000000000000001"] || ids["1798000000002-00000000000000000000000000000002"] ||
		!ids["1798000000003-00000000000000000000000000000003"] || !ids["1798000000004-00000000000000000000000000000004"] || !ids["direct-"+key1] {
		t.Fatalf("records kept = %v", ids)
	}
	if len(h.orca.sent()) != 1 {
		t.Fatalf("sends = %+v, want only the resumed send", h.orca.sent())
	}
}
