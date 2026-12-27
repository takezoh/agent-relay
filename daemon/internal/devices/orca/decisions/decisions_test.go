package decisions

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

	"github.com/takezoh/agent-relay/daemon/internal/approval"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

const (
	botA   = "00000000-0000-4000-8000-000000000011"
	botB   = "00000000-0000-4000-8000-000000000012"
	caller = "cf:duet/duet"
)

// clock is the test's now; executors read it for expiry decisions.
type clock struct{ ms atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.ms.Store(time.Date(2026, 12, 24, 1, 0, 0, 0, time.UTC).UnixMilli())
	return c
}
func (c *clock) Now() time.Time          { return time.UnixMilli(c.ms.Load()) }
func (c *clock) Advance(d time.Duration) { c.ms.Add(d.Milliseconds()) }

// fakeAuth answers like Agent Auth: the first decision wins, an approved
// request past its expiry reads as expired and returns no operation.
type fakeAuth struct {
	mu          sync.Mutex
	now         func() time.Time
	ops         map[string]approval.Operation
	decided     map[string]approval.Status
	completions map[string]string
	creates     int
	results     int
	completes   int
	createErr   error
	resultErr   error
}

func newAuth(now func() time.Time) *fakeAuth {
	return &fakeAuth{now: now, ops: map[string]approval.Operation{}, decided: map[string]approval.Status{}, completions: map[string]string{}}
}

func (f *fakeAuth) Create(_ context.Context, id string, op approval.Operation) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates++
	if f.createErr != nil {
		return "", f.createErr
	}
	f.ops[id] = op
	return "https://approval.example.invalid/approval/" + id, nil
}

func (f *fakeAuth) Result(_ context.Context, id string) (approval.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.results++
	if f.resultErr != nil {
		return approval.State{}, f.resultErr
	}
	op, ok := f.ops[id]
	switch {
	case !ok:
		return approval.State{Status: approval.Expired}, nil
	case f.completions[id] != "":
		return approval.State{Status: approval.Completed, Result: f.completions[id]}, nil
	case f.decided[id] == approval.Denied:
		return approval.State{Status: approval.Denied}, nil
	case f.now().UnixMilli() >= op.ExpiresAt:
		return approval.State{Status: approval.Expired}, nil
	case f.decided[id] == approval.Approved:
		copied := op
		return approval.State{Status: approval.Approved, Operation: &copied}, nil
	}
	return approval.State{Status: approval.Pending}, nil
}

func (f *fakeAuth) Complete(_ context.Context, id, result string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completes++
	f.completions[id] = result
	return nil
}

func (f *fakeAuth) counts() (creates, results, completes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.results, f.completes
}

func (f *fakeAuth) decide(id string, status approval.Status) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decided[id] = status
}

func (f *fakeAuth) completion(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.completions[id]
}

// fakeOrca holds each bot's items and records sends.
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
	auth  *fakeAuth
	orca  *fakeOrca
	svc   *Service
	stop  context.CancelFunc
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, path: filepath.Join(t.TempDir(), FileName), clock: newClock()}
	h.auth = newAuth(h.clock.Now)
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
		Path: h.path, Auth: h.auth, Orca: h.orca, Approver: "owner-subject",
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

func (h *harness) submit(requestID string, ds ...tools.Decision) (Submission, error) {
	h.t.Helper()
	input, err := tools.CanonicalInput(tools.DecideInput{Caller: caller, Decisions: ds})
	if err != nil {
		h.t.Fatal(err)
	}
	return h.svc.Submit(context.Background(), caller, requestID, ds, input)
}

func (h *harness) waitStatus(id string, want Status) StatusView {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		view, ok := h.svc.Status(id)
		if ok && view.Status == want {
			return view
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("approval %s is %+v, want %s", id, view, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestApprovedDecisionsAreSentFromTheFrozenOperation(t *testing.T) {
	h := newHarness(t)
	sub, err := h.submit("req-1", decision(botA, 12, "e100", "Yes"), decision(botB, 13, "e130", "No"))
	if err != nil {
		t.Fatal(err)
	}
	if sub.ApprovalURL == "" || sub.ExpiresAt != h.clock.Now().Add(DefaultTTL).UnixMilli() || len(sub.Decisions) != 2 {
		t.Fatalf("submission = %+v", sub)
	}
	time.Sleep(20 * time.Millisecond)
	if got := len(h.orca.sent()); got != 0 {
		t.Fatalf("nothing may be sent before the approval: %d sends", got)
	}
	if view := h.svc.QuestionDecision(botA, 12, "e100"); view == nil || view.Status != "pending" || view.ApprovalURL != sub.ApprovalURL || view.ExpiresAt == "" {
		t.Fatalf("question decision while pending = %+v", view)
	}

	h.auth.decide(sub.ApprovalID, approval.Approved)
	view := h.waitStatus(sub.ApprovalID, Completed)
	sends := h.orca.sent()
	if len(sends) != 2 || len(view.Results) != 2 {
		t.Fatalf("sends = %+v results = %+v", sends, view.Results)
	}
	byBot := map[string]orca.SendRequest{}
	for _, s := range sends {
		byBot[s.BotUUID] = s
	}
	a := byBot[botA]
	if a.Item != 12 || a.Subject != "Owner decision on item #12" || !strings.Contains(a.Body, "- Go ahead? → Yes") ||
		!strings.Contains(a.Body, "(approval "+sub.ApprovalID+")") || a.IdempotencyKey != "orca.decide/"+sub.ApprovalID+"/"+botA+"/12" {
		t.Fatalf("send to A = %+v", a)
	}
	for _, r := range view.Results {
		if r.Outcome != OutcomeSent || r.MessageID == "" {
			t.Fatalf("result = %+v", r)
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for h.auth.completion(sub.ApprovalID) == "" && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := h.auth.completion(sub.ApprovalID); !strings.Contains(got, `"outcome":"sent"`) {
		t.Fatalf("Agent Auth completion = %q", got)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != "sent" || q.ApprovalURL != "" {
		t.Fatalf("question decision after send = %+v", q)
	}
	if _, err := h.submit("req-2", decision(botA, 12, "e100", "No")); !isAlreadyDecided(err, sub.ApprovalID) {
		t.Fatalf("a sent question must not be decided again: %v", err)
	}
}

func isAlreadyDecided(err error, id string) bool {
	var already *AlreadyDecided
	return errors.As(err, &already) && already.ApprovalID == id
}

func TestDeniedAndExpiredSendNothingAndOpenTheQuestionAgain(t *testing.T) {
	for _, status := range []approval.Status{approval.Denied, approval.Expired} {
		t.Run(string(status), func(t *testing.T) {
			h := newHarness(t)
			sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
			if err != nil {
				t.Fatal(err)
			}
			if status == approval.Denied {
				h.auth.decide(sub.ApprovalID, approval.Denied)
			} else {
				h.clock.Advance(DefaultTTL)
			}
			h.waitStatus(sub.ApprovalID, Status(status))
			if got := len(h.orca.sent()); got != 0 {
				t.Fatalf("%d sends", got)
			}
			if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || !q.Open() {
				t.Fatalf("question decision = %+v, want open", q)
			}
			if _, err := h.submit("", decision(botA, 12, "e100", "No")); err != nil {
				t.Fatalf("the question must open again: %v", err)
			}
		})
	}
}

// An approval made inside the last poll interval can already read as
// expired: nothing is sent and the record says expired.
func TestAnApprovalReadAfterItsExpirySendsNothing(t *testing.T) {
	h := newHarness(t)
	h.auth.mu.Lock()
	h.auth.resultErr = errors.New("unreachable")
	h.auth.mu.Unlock()
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.clock.Advance(DefaultTTL)
	h.auth.mu.Lock()
	h.auth.resultErr = nil
	h.auth.mu.Unlock()
	h.waitStatus(sub.ApprovalID, Expired)
	if got := len(h.orca.sent()); got != 0 {
		t.Fatalf("%d sends", got)
	}
}

func TestAQuestionThatChangedBeforeTheSendIsStale(t *testing.T) {
	h := newHarness(t)
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"), decision(botA, 14, "e140", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.orca.setStatus(botA, 12, "in_progress") // answered in Orca meanwhile
	h.auth.decide(sub.ApprovalID, approval.Approved)
	view := h.waitStatus(sub.ApprovalID, Completed)
	sends := h.orca.sent()
	if len(sends) != 1 || sends[0].Item != 14 {
		t.Fatalf("sends = %+v", sends)
	}
	outcomes := map[int]string{}
	for _, r := range view.Results {
		outcomes[r.Item] = r.Outcome
	}
	if outcomes[12] != OutcomeStale || outcomes[14] != OutcomeSent {
		t.Fatalf("outcomes = %v", outcomes)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != OutcomeStale || !q.Open() {
		t.Fatalf("stale question = %+v", q)
	}
}

// Status calls while an approval is sending change nothing: only the
// executor sends, once.
func TestStatusCallsWhileSendingSendNothingTwice(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	for i := 0; i < 50; i++ {
		if view, _ := h.svc.Status(sub.ApprovalID); view.Status != Sending {
			t.Fatalf("status = %s", view.Status)
		}
	}
	close(h.orca.hold)
	h.waitStatus(sub.ApprovalID, Completed)
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("%d sends, want 1", got)
	}
}

func TestARestartWhilePendingKeepsWatching(t *testing.T) {
	h := newHarness(t)
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.restart()
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != "pending" {
		t.Fatalf("the record must survive the restart: %+v", q)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Completed)
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("%d sends", got)
	}
}

// A restart while sending, even past the expiry when Agent Auth no longer
// returns the operation, resends from the saved copy what has no recorded
// outcome, with the same retry key, so Orca replays a send it already took.
func TestARestartWhileSendingResendsFromTheSavedCopy(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	h.stop()
	close(h.orca.hold)
	h.svc.Wait()
	// The daemon died after Orca took the send and before the outcome was
	// written: the file holds the sending approval and its copy, no result.
	var file stateFile
	raw, _ := os.ReadFile(h.path)
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Approvals) != 1 || file.Approvals[0].Status != Sending || file.Approvals[0].Operation == nil {
		t.Fatalf("state file = %s", raw)
	}
	file.Approvals[0].Results = nil
	raw, _ = json.Marshal(file)
	if err := os.WriteFile(h.path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(DefaultTTL + time.Minute) // Agent Auth now reads expired

	h.orca.hold = nil
	h.restart()
	view := h.waitStatus(sub.ApprovalID, Completed)
	sends := h.orca.sent()
	if len(sends) != 2 || sends[0].IdempotencyKey != sends[1].IdempotencyKey ||
		sends[1].IdempotencyKey != "orca.decide/"+sub.ApprovalID+"/"+botA+"/12" {
		t.Fatalf("sends = %+v", sends)
	}
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("results = %+v", view.Results)
	}
}

// A resumed approval does not resend what it recorded as sent.
func TestARestartAfterARecordedSendSendsNothingMore(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"), decision(botB, 13, "e130", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	h.stop()
	close(h.orca.hold)
	h.svc.Wait()
	before := len(h.orca.sent())
	h.orca.hold = nil
	h.restart()
	h.waitStatus(sub.ApprovalID, Completed)
	if got := len(h.orca.sent()); got != 2 || before > 2 {
		t.Fatalf("sends = %d (before restart %d), want 2 in total", got, before)
	}
}

func TestAnApprovalWithoutASavedCopyIsNeverSent(t *testing.T) {
	h := newHarness(t)
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.stop()
	h.svc.Wait()
	raw, _ := os.ReadFile(h.path)
	edited := strings.Replace(string(raw), `"status": "pending"`, `"status": "sending"`, 1)
	if err := os.WriteFile(h.path, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart()
	h.waitStatus(sub.ApprovalID, Expired)
	if got := len(h.orca.sent()); got != 0 {
		t.Fatalf("%d sends", got)
	}
}

func TestARetriedFirstCallReturnsTheSameApproval(t *testing.T) {
	h := newHarness(t)
	first, err := h.submit("req-1", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	again, ok, err := h.svc.Repeat(caller, "req-1")
	if err != nil || !ok || again.ApprovalID != first.ApprovalID || again.ApprovalURL != first.ApprovalURL {
		t.Fatalf("repeat = %+v %v %v", again, ok, err)
	}
	second, err := h.submit("req-1", decision(botA, 12, "e100", "Yes"))
	if err != nil || second.ApprovalID != first.ApprovalID {
		t.Fatalf("second = %+v %v", second, err)
	}
	if _, ok, _ := h.svc.Repeat("cf:other/agent", "req-1"); ok {
		t.Fatal("another caller's request_id must not match")
	}
	h.clock.Advance(RequestMemory + time.Second)
	if _, err := h.submit("req-other", decision(botB, 13, "e130", "Yes")); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := h.svc.Repeat(caller, "req-1"); ok {
		t.Fatal("a request_id is remembered for 10 minutes only")
	}
	if h.auth.creates != 2 {
		t.Fatalf("Agent Auth creates = %d, want 2", h.auth.creates)
	}
}

// Two first calls at once for one question (a double press of Commit, with
// the daemon running four tool calls in parallel): exactly one passes.
func TestTwoFirstCallsAtOnceForOneQuestion(t *testing.T) {
	h := newHarness(t)
	var wg sync.WaitGroup
	results := make([]error, 8)
	ids := make([]string, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sub, err := h.submit(fmt.Sprintf("press-%d", i), decision(botA, 12, "e100", "Yes"))
			results[i], ids[i] = err, sub.ApprovalID
		}(i)
	}
	wg.Wait()
	passed := 0
	var winner string
	for i, err := range results {
		if err == nil {
			passed++
			winner = ids[i]
		}
	}
	if passed != 1 {
		t.Fatalf("%d calls passed: %v", passed, results)
	}
	for _, err := range results {
		if err != nil && !isAlreadyDecided(err, winner) {
			t.Fatalf("refusal = %v, want already_decided naming %s", err, winner)
		}
	}
}

func TestAFailedCreateLeavesNoRecord(t *testing.T) {
	h := newHarness(t)
	h.auth.createErr = errors.New("HTTP 502")
	if _, err := h.submit("req-1", decision(botA, 12, "e100", "Yes")); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("submit = %v", err)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q != nil {
		t.Fatalf("no record may stay: %+v", q)
	}
	h.auth.createErr = nil
	if _, err := h.submit("req-1", decision(botA, 12, "e100", "Yes")); err != nil {
		t.Fatalf("the question stays open: %v", err)
	}
}

func refused() error {
	return &orca.SendError{Outcome: orca.OutcomeRefused, Reason: orca.ReasonNotFound, Message: "orca refused"}
}

func unknownOutcome() error {
	return &orca.SendError{Outcome: orca.OutcomeUnknown, Reason: orca.ReasonTimeout, Message: "orca CLI did not answer"}
}

// A refused send reached nobody, so the question opens again.
func TestAFailedSendIsRecordedAndOpensTheQuestion(t *testing.T) {
	h := newHarness(t)
	h.orca.sendErr = refused()
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	view := h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeFailed || !strings.Contains(view.Results[0].Error, "refused") {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || !q.Open() {
		t.Fatalf("question = %+v", q)
	}
}

func TestAnUnreadableStateFileIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(Options{Path: path, Auth: newAuth(time.Now), Orca: &fakeOrca{}, Approver: "owner",
		Resolve: func(context.Context, string) (orca.Bot, error) { return orca.Bot{}, nil }})
	if err == nil || !strings.Contains(err.Error(), "not readable") {
		t.Fatalf("New = %v", err)
	}
}

func TestFinishedApprovalsArePrunedAfterTheRetention(t *testing.T) {
	h := newHarness(t)
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Denied)
	h.waitStatus(sub.ApprovalID, Denied)
	h.clock.Advance(Retention + time.Minute)
	h.restart()
	if _, ok := h.svc.Status(sub.ApprovalID); ok {
		t.Fatal("a finished approval past the retention must be pruned")
	}
}

// A send whose outcome is unknown is repeated with the same retry key, so
// Orca replays a send it already took instead of delivering it twice.
func TestAnUnknownSendIsRepeatedWithTheSameKey(t *testing.T) {
	h := newHarness(t)
	h.orca.errs = []error{unknownOutcome(), unknownOutcome()}
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	view := h.waitStatus(sub.ApprovalID, Completed)
	h.orca.mu.Lock()
	attempts := append([]orca.SendRequest(nil), h.orca.attempts...)
	h.orca.mu.Unlock()
	if len(attempts) != 3 || attempts[0].IdempotencyKey != attempts[2].IdempotencyKey {
		t.Fatalf("attempts = %+v", attempts)
	}
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("results = %+v", view.Results)
	}
}

// A send that stays unknown may have reached the bot: the question stays
// closed, so it cannot be decided a second time through decide.
func TestASendThatStaysUnknownKeepsTheQuestionClosed(t *testing.T) {
	h := newHarness(t)
	h.orca.sendErr = unknownOutcome()
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	view := h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != OutcomeUnknown || q.Open() {
		t.Fatalf("question = %+v, want closed", q)
	}
	if _, err := h.submit("", decision(botA, 12, "e100", "No")); !isAlreadyDecided(err, sub.ApprovalID) {
		t.Fatalf("a second decision must be refused: %v", err)
	}
}

// A daemon stopping mid-send records nothing for that send: the resumed
// executor sends again with the same key.
func TestAStopMidSendRecordsNothing(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	h.orca.honorCtx = true
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	h.stop()
	h.svc.Wait()
	if view, _ := h.svc.Status(sub.ApprovalID); len(view.Results) != 0 || view.Status != Sending {
		t.Fatalf("after the stop = %+v, want sending with no result", view)
	}
	h.orca.hold, h.orca.honorCtx = nil, false
	h.restart()
	view := h.waitStatus(sub.ApprovalID, Completed)
	if sends := h.orca.sent(); len(sends) != 1 || len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("sends = %+v results = %+v", sends, view.Results)
	}
}

// A refusal after an unknown attempt does not prove the first one never
// arrived: the question stays closed.
func TestARefusalAfterAnUnknownSendStaysUnknown(t *testing.T) {
	h := newHarness(t)
	h.orca.errs = []error{unknownOutcome(), refused()}
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	view := h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Open() {
		t.Fatalf("question = %+v, want closed", q)
	}
}

// A send started before a crash that the resumed run cannot confirm (the
// item already changed, here because the bot acted on it) is unknown, not
// stale, so the question does not open again.
func TestAResumedSendThatCannotBeConfirmedIsUnknown(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	h.orca.honorCtx = true
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	h.stop()
	h.svc.Wait()
	raw, _ := os.ReadFile(h.path)
	if !strings.Contains(string(raw), `"attempted"`) {
		t.Fatalf("the send must be marked as started before it runs:\n%s", raw)
	}
	h.orca.setStatus(botA, 12, "in_progress")
	h.orca.hold, h.orca.honorCtx = nil, false
	h.restart()
	view := h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown || len(h.orca.sent()) != 0 {
		t.Fatalf("results = %+v sends = %d", view.Results, len(h.orca.sent()))
	}
}

// A bot Orca cannot read when the approval comes in does not use it up: the
// readable bot's decision is sent at once, the other waits (still reserved
// and shown as sending) and is sent, after the same live check, once Orca can
// be read again. Agent Auth is completed only then.
func TestAnUnreadableBotWaitsInsteadOfUsingUpTheApproval(t *testing.T) {
	h := newHarness(t)
	h.orca.setListErr(botB, errors.New("paired server offline"))
	sub, err := h.submit("", decision(botA, 12, "e100", "Yes"), decision(botB, 13, "e130", "No"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	deadline := time.Now().Add(3 * time.Second)
	for len(h.orca.sent()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(30 * time.Millisecond) // several retries of B's read
	view, _ := h.svc.Status(sub.ApprovalID)
	if view.Status != Sending || len(view.Results) != 1 || view.Results[0].Bot != botA || view.Results[0].Outcome != OutcomeSent {
		t.Fatalf("while B is unreadable = %+v", view)
	}
	if q := h.svc.QuestionDecision(botB, 13, "e130"); q == nil || q.Status != "sending" || q.Open() {
		t.Fatalf("B's question while waiting = %+v, want sending and closed", q)
	}
	if _, err := h.submit("", decision(botB, 13, "e130", "Yes")); !isAlreadyDecided(err, sub.ApprovalID) {
		t.Fatalf("B's question must stay reserved while it waits: %v", err)
	}
	if h.auth.completion(sub.ApprovalID) != "" {
		t.Fatal("Agent Auth must not be completed while a decision waits")
	}

	h.orca.setListErr(botB, nil)
	view = h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 2 || len(h.orca.sent()) != 2 {
		t.Fatalf("after B recovered = %+v, %d sends", view.Results, len(h.orca.sent()))
	}
	for _, r := range view.Results {
		if r.Outcome != OutcomeSent {
			t.Fatalf("result = %+v", r)
		}
	}
}

// The live check still runs right before the late send: an item answered
// in Orca during the outage is stale, and nothing is sent for it.
func TestAWaitingDecisionIsCheckedAgainWhenOrcaCanBeRead(t *testing.T) {
	h := newHarness(t)
	h.orca.setListErr(botB, errors.New("paired server offline"))
	sub, err := h.submit("", decision(botB, 13, "e130", "No"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	time.Sleep(20 * time.Millisecond)
	h.orca.setStatus(botB, 13, "in_progress")
	h.orca.setListErr(botB, nil)
	view := h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeStale || len(h.orca.sent()) != 0 {
		t.Fatalf("results = %+v sends = %d", view.Results, len(h.orca.sent()))
	}
}

// A bot that stays unreadable until shortly before Agent Auth forgets the
// request gets a failed outcome, so the approval completes and the question
// opens again.
func TestABotUnreadableUntilTheRetentionFails(t *testing.T) {
	h := newHarness(t)
	h.orca.setListErr(botB, errors.New("paired server offline"))
	sub, err := h.submit("", decision(botB, 13, "e130", "No"))
	if err != nil {
		t.Fatal(err)
	}
	h.auth.decide(sub.ApprovalID, approval.Approved)
	h.waitStatus(sub.ApprovalID, Sending)
	h.clock.Advance(agentAuthRetention - readGiveUpMargin)
	view := h.waitStatus(sub.ApprovalID, Completed)
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeFailed || !strings.Contains(view.Results[0].Error, "offline") {
		t.Fatalf("results = %+v", view.Results)
	}
	if q := h.svc.QuestionDecision(botB, 13, "e130"); q == nil || !q.Open() {
		t.Fatalf("question = %+v, want open", q)
	}
}

const (
	directCaller = "ws:stub:agent-briefing/briefing"
	directKey    = "0123456789abcdef0123456789abcdef"
)

// submitDirect runs a direct first call as the device does: claim the
// request_id (or get the repeat), then submit and release the claim.
func (h *harness) submitDirect(requestID string, request []tools.DecisionArg, candidates []tools.Decision, stale []Result) (DirectStatus, error) {
	h.t.Helper()
	status, found, release, err := h.svc.StartDirect(requestID, request)
	if found || err != nil {
		return status, err
	}
	defer release()
	return h.svc.SubmitDirect(directCaller, requestID, candidates, stale)
}

// repeatDirect asks for request_id's record; a claim it takes is released.
func (h *harness) repeatDirect(requestID string, request []tools.DecisionArg) (DirectStatus, bool, error) {
	h.t.Helper()
	status, found, release, err := h.svc.StartDirect(requestID, request)
	if release != nil {
		release()
	}
	return status, found, err
}

func directRequest(ds ...tools.Decision) []tools.DecisionArg {
	request := make([]tools.DecisionArg, 0, len(ds))
	for _, d := range ds {
		answers := make([]tools.AnswerArg, 0, len(d.Answers))
		for _, a := range d.Answers {
			answers = append(answers, tools.AnswerArg{Ask: a.Ask, Choices: append([]string(nil), a.Choices...)})
		}
		request = append(request, tools.DecisionArg{Bot: d.Bot, Item: d.Item, QuestionEvent: d.QuestionEvent, Answers: answers})
	}
	return request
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

// waitAttempted waits until the executor has persisted the Attempted mark,
// under the service lock, so a test can read the state file without racing a
// rename on Windows.
func (h *harness) waitAttempted(id string) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.svc.mu.Lock()
		a := h.svc.approvals[id]
		marked := a != nil && len(a.Attempted) > 0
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

func TestDirectSendCreatesASendingRecordAndNeverCallsAgentAuth(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	d := decision(botA, 12, "e100", "Yes")
	st, err := h.submitDirect(directKey, directRequest(d), []tools.Decision{d}, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := "direct-" + directKey
	if st.Status != Sending || len(st.Results) != 0 {
		t.Fatalf("submit = %+v", st)
	}
	h.waitAttempted(id)
	// The record is persisted before the call returns, with the batch in Input
	// and the operation tool that tells it apart from an Agent Auth approval.
	file := readState(t, h.path)
	if len(file.Approvals) != 1 {
		t.Fatalf("state = %+v", file)
	}
	rec := file.Approvals[0]
	if rec.ID != id || rec.Caller != directCaller || rec.Status != Sending || !rec.Reported ||
		rec.CreatedAt != h.clock.Now().UnixMilli() || rec.UpdatedAt != rec.CreatedAt || rec.ExpiresAt != rec.CreatedAt ||
		rec.Input == "" || rec.Operation == nil || rec.Operation.Tool != tools.AnswerOperation || rec.Operation.Input != rec.Input {
		t.Fatalf("record = %+v", rec)
	}
	input, err := tools.ParseInput(rec.Input)
	if err != nil || input.Caller != directCaller || len(input.Decisions) != 1 || input.Decisions[0].Item != 12 {
		t.Fatalf("record input = %q (%v)", rec.Input, err)
	}
	if len(file.Requests) != 0 {
		t.Fatalf("a direct record must not add a request ref: %+v", file.Requests)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != "sending" || q.ApprovalID != id || q.ApprovalURL != "" || q.ExpiresAt != "" {
		t.Fatalf("question decision while sending = %+v", q)
	}
	// A repeat while sending returns the current status and sends nothing.
	repeat, ok, err := h.repeatDirect(directKey, directRequest(d))
	if err != nil || !ok || repeat.Status != Sending || len(repeat.Results) != 0 {
		t.Fatalf("repeat while sending = %+v ok=%v err=%v", repeat, ok, err)
	}
	close(h.orca.hold)
	h.orca.hold = nil
	view := h.waitStatus(id, Completed)
	sends := h.orca.sent()
	if len(sends) != 1 || sends[0].Item != 12 || sends[0].IdempotencyKey != "orca.decide/"+id+"/"+botA+"/12" ||
		sends[0].Subject != "Owner decision on item #12" ||
		!strings.HasSuffix(sends[0].Body, "The owner chose this answer on Agent Briefing's screen.\n") ||
		strings.Contains(sends[0].Body, directCaller) || strings.Contains(sends[0].Body, "Agent Auth") {
		t.Fatalf("sends = %+v", sends)
	}
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent || view.Results[0].MessageID == "" {
		t.Fatalf("results = %+v", view.Results)
	}
	if creates, results, completes := h.auth.counts(); creates != 0 || results != 0 || completes != 0 {
		t.Fatalf("Agent Auth calls = create %d, result %d, complete %d; want zero", creates, results, completes)
	}
	if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != "sent" || q.ApprovalID != id || q.ApprovalURL != "" || q.ExpiresAt != "" {
		t.Fatalf("question decision after send = %+v", q)
	}
}

func TestDirectRepeatSurvivesRequestMemoryAndRestart(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	st, err := h.submitDirect(directKey, directRequest(d), []tools.Decision{d}, nil)
	if err != nil || st.Status != Sending {
		t.Fatalf("submit = %+v %v", st, err)
	}
	id := "direct-" + directKey
	h.waitStatus(id, Completed)
	h.clock.Advance(RequestMemory + time.Minute)
	repeat, ok, err := h.repeatDirect(directKey, directRequest(d))
	if err != nil || !ok || repeat.Status != Completed || len(repeat.Results) != 1 || repeat.Results[0].Outcome != OutcomeSent {
		t.Fatalf("repeat after RequestMemory = %+v ok=%v err=%v", repeat, ok, err)
	}
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("repeat sent again: %d sends", got)
	}
	h.restart()
	repeat, ok, err = h.repeatDirect(directKey, directRequest(d))
	if err != nil || !ok || repeat.Status != Completed || len(repeat.Results) != 1 || repeat.Results[0].Outcome != OutcomeSent {
		t.Fatalf("repeat after restart = %+v ok=%v err=%v", repeat, ok, err)
	}
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("repeat after restart sent again: %d sends", got)
	}
	if creates, results, completes := h.auth.counts(); creates != 0 || results != 0 || completes != 0 {
		t.Fatalf("Agent Auth calls = create %d, result %d, complete %d; want zero", creates, results, completes)
	}
}

func TestDirectRepeatRefusesOtherDecisions(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	id := "direct-" + directKey
	if _, err := h.submitDirect(directKey, directRequest(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	h.waitStatus(id, Completed)
	other := decision(botA, 14, "e140", "Yes")
	repeat, ok, err := h.repeatDirect(directKey, directRequest(other))
	if !ok || !errors.Is(err, ErrDirectMismatch) || err.Error() != "this send key already sent other answers; read the screen again" {
		t.Fatalf("other decision repeat = %+v ok=%v err=%v", repeat, ok, err)
	}
	changedEvent := decision(botA, 12, "e099", "Yes")
	if _, _, err := h.repeatDirect(directKey, directRequest(changedEvent)); !errors.Is(err, ErrDirectMismatch) {
		t.Fatalf("changed event repeat = %v", err)
	}
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("repeat sent again: %d sends", got)
	}

	// A pre-filled stale card is matched by bot and item (its event is not
	// stored in the record); the batch decision still needs its exact event.
	h2 := newHarness(t)
	good := decision(botA, 12, "e100", "Yes")
	badArg := tools.DecisionArg{Bot: botA, Item: 14, QuestionEvent: "e099",
		Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}}
	stale := Result{Bot: botA, Item: 14, Outcome: OutcomeStale, Error: "item 14 of Bot 11 now asks a different question"}
	request := []tools.DecisionArg{
		{Bot: botA, Item: 12, QuestionEvent: "e100", Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}},
		badArg,
	}
	id2 := "direct-1123456789abcdef0123456789abcdef"
	if _, err := h2.submitDirect("1123456789abcdef0123456789abcdef", request, []tools.Decision{good}, []Result{stale}); err != nil {
		t.Fatal(err)
	}
	h2.waitStatus(id2, Completed)
	// The same bot and item match even with another event for the pre-filled card.
	otherStaleEvent := append([]tools.DecisionArg(nil), request...)
	otherStaleEvent[1] = tools.DecisionArg{Bot: botA, Item: 14, QuestionEvent: "e140",
		Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}}
	if _, ok, err := h2.repeatDirect("1123456789abcdef0123456789abcdef", otherStaleEvent); err != nil || !ok {
		t.Fatalf("pre-filled card must match by bot and item: ok=%v err=%v", ok, err)
	}
	if _, _, err := h2.repeatDirect("1123456789abcdef0123456789abcdef", directRequest(good)); !errors.Is(err, ErrDirectMismatch) {
		t.Fatalf("a repeat missing the pre-filled card must be refused: %v", err)
	}
}

func TestTwoDirectFirstCallsAtOnceMakeOneRecord(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	id := "direct-" + directKey
	var wg sync.WaitGroup
	errs := make([]error, 8)
	stats := make([]DirectStatus, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			stats[i], errs[i] = h.submitDirect(directKey, directRequest(d), []tools.Decision{d}, nil)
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
	h.waitStatus(id, Completed)
	file := readState(t, h.path)
	if len(file.Approvals) != 1 || file.Approvals[0].ID != id {
		t.Fatalf("state has %d approvals, want one direct record", len(file.Approvals))
	}
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
	if creates, results, completes := h.auth.counts(); creates != 0 || results != 0 || completes != 0 {
		t.Fatalf("Agent Auth calls = create %d, result %d, complete %d; want zero", creates, results, completes)
	}
}

// A first call holds its request_id until it releases it: a second first
// call is refused meanwhile, and a call that released without submitting left
// no record, so the next one starts afresh. This is what lets the device say
// that a first call which could not read Orca sent nothing.
func TestDirectClaimKeepsOtherFirstCallsOut(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	_, found, release, err := h.svc.StartDirect(directKey, directRequest(d))
	if found || err != nil || release == nil {
		t.Fatalf("first claim: found=%v err=%v", found, err)
	}
	if _, found, second, err := h.svc.StartDirect(directKey, directRequest(d)); found || second != nil || !errors.Is(err, ErrInFlight) {
		t.Fatalf("second first call while claimed: found=%v err=%v", found, err)
	}
	release()
	if file := readState(t, h.path); len(file.Approvals) != 0 {
		t.Fatalf("a released claim left %d record(s)", len(file.Approvals))
	}
	if got := len(h.orca.sent()); got != 0 {
		t.Fatalf("a released claim sent %d", got)
	}
	if _, err := h.submitDirect(directKey, directRequest(d), []tools.Decision{d}, nil); err != nil {
		t.Fatalf("a later first call: %v", err)
	}
	h.waitStatus("direct-"+directKey, Completed)
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
}

func TestDirectAndDecideHoldEachOther(t *testing.T) {
	// A pending Agent Auth approval holds its question: the direct card fails,
	// the rest of the batch still sends.
	h := newHarness(t)
	if _, err := h.submit("req-pending", decision(botA, 12, "e100", "Yes")); err != nil {
		t.Fatal(err)
	}
	good := decision(botA, 14, "e140", "No")
	request := append([]tools.DecisionArg{
		{Bot: botA, Item: 12, QuestionEvent: "e100", Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}},
	}, directRequest(good)...)
	st, err := h.submitDirect(directKey, request, []tools.Decision{good, decision(botA, 12, "e100", "Yes")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Status != Sending || len(st.Results) != 1 || st.Results[0].Bot != botA || st.Results[0].Item != 12 ||
		st.Results[0].Outcome != OutcomeFailed || !strings.Contains(st.Results[0].Error, "already has a decision waiting or sent") {
		t.Fatalf("direct batch against pending decide = %+v", st)
	}
	id := "direct-" + directKey
	view := h.waitStatus(id, Completed)
	if len(view.Results) != 2 || len(h.orca.sent()) != 1 || h.orca.sent()[0].Item != 14 {
		t.Fatalf("results = %+v sends = %+v", view.Results, h.orca.sent())
	}
	file := readState(t, h.path)
	var direct *Approval
	for _, a := range file.Approvals {
		if a.ID == id {
			direct = a
		}
	}
	if direct == nil {
		t.Fatalf("direct record missing: %+v", file.Approvals)
	}
	if input, err := tools.ParseInput(direct.Input); err != nil || len(input.Decisions) != 1 || input.Decisions[0].Item != 14 {
		t.Fatalf("direct record must hold only the sendable batch: %+v (%v)", direct, err)
	}
	if creates, _, _ := h.auth.counts(); creates != 1 {
		t.Fatalf("direct must not create an approval: creates = %d, want 1 (the pending decide)", creates)
	}

	// A direct record holds its question: decide is refused with already_decided.
	h2 := newHarness(t)
	h2.orca.hold = make(chan struct{})
	d := decision(botA, 12, "e100", "Yes")
	if _, err := h2.submitDirect(directKey, directRequest(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	directID := "direct-" + directKey
	if _, err := h2.submit("req-later", decision(botA, 12, "e100", "No")); !isAlreadyDecided(err, directID) {
		t.Fatalf("decide on a direct record = %v, want already_decided naming %s", err, directID)
	}
	close(h2.orca.hold)
	h2.orca.hold = nil
	h2.waitStatus(directID, Completed)
	if got := len(h2.orca.sent()); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
}

func TestDirectBatchWithNothingSendableCreatesNoRecord(t *testing.T) {
	h := newHarness(t)
	stale := Result{Bot: botA, Item: 12, Outcome: OutcomeStale, Error: "item 12 of Bot 11 now asks a different question"}
	request := []tools.DecisionArg{{Bot: botA, Item: 12, QuestionEvent: "e099", Answers: []tools.AnswerArg{{Ask: 0, Choices: []string{"Yes"}}}}}
	st, err := h.submitDirect(directKey, request, nil, []Result{stale})
	if err != nil || st.Status != Completed || len(st.Results) != 1 || st.Results[0].Outcome != OutcomeStale {
		t.Fatalf("stale-only batch = %+v %v", st, err)
	}
	if _, ok, err := h.repeatDirect(directKey, request); ok || err != nil {
		t.Fatalf("stale-only batch must create no record: ok=%v err=%v", ok, err)
	}
	if file := readState(t, h.path); len(file.Approvals) != 0 {
		t.Fatalf("state approvals = %d, want 0", len(file.Approvals))
	}

	// A held-only batch also creates no record.
	if _, err := h.submit("req-pending", decision(botB, 13, "e130", "Yes")); err != nil {
		t.Fatal(err)
	}
	d := decision(botB, 13, "e130", "Yes")
	st, err = h.submitDirect("1123456789abcdef0123456789abcdef", directRequest(d), []tools.Decision{d}, nil)
	if err != nil || st.Status != Completed || len(st.Results) != 1 || st.Results[0].Outcome != OutcomeFailed {
		t.Fatalf("held-only batch = %+v %v", st, err)
	}
	file := readState(t, h.path)
	if len(file.Approvals) != 1 {
		t.Fatalf("state approvals = %d, want the pending decide only", len(file.Approvals))
	}
}

func TestDirectRecordResumesAfterRestartWithSameRetryKey(t *testing.T) {
	h := newHarness(t)
	h.orca.hold = make(chan struct{})
	h.orca.replayByKey = true
	d := decision(botA, 12, "e100", "Yes")
	reqID := "2223456789abcdef0123456789abcdef"
	if _, err := h.submitDirect(reqID, directRequest(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	id := "direct-" + reqID
	h.waitStatus(id, Sending)
	h.waitAttempted(id)
	h.stop()
	close(h.orca.hold)
	h.svc.Wait()
	// Simulate a daemon killed after Orca took the send and before the outcome
	// was written: the record is still sending, marked attempted, with no result.
	file := readState(t, h.path)
	found := false
	for _, a := range file.Approvals {
		if a.ID == id {
			a.Status, a.Results = Sending, nil
			found = true
		}
	}
	if !found {
		t.Fatalf("direct record missing: %s", mustRead(t, h.path))
	}
	writeState(t, h.path, file)
	// Orca already delivered once, and will replay that receipt for the same key.
	before := h.orca.sent()
	if len(before) != 1 || before[0].IdempotencyKey != "orca.decide/"+id+"/"+botA+"/12" {
		t.Fatalf("first delivery = %+v", before)
	}
	h.orca.hold = nil
	h.restart()
	view := h.waitStatus(id, Completed)
	sends := h.orca.sent()
	h.orca.mu.Lock()
	attempts := append([]orca.SendRequest(nil), h.orca.attempts...)
	h.orca.mu.Unlock()
	if len(sends) != 1 || len(attempts) < 2 || attempts[len(attempts)-1].IdempotencyKey != attempts[0].IdempotencyKey ||
		attempts[0].IdempotencyKey != "orca.decide/"+id+"/"+botA+"/12" {
		t.Fatalf("attempts = %+v sends = %+v", attempts, sends)
	}
	if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeSent || view.Results[0].MessageID != "msg_000000000001" {
		t.Fatalf("results = %+v", view.Results)
	}
	if creates, results, completes := h.auth.counts(); creates != 0 || results != 0 || completes != 0 {
		t.Fatalf("Agent Auth calls = create %d, result %d, complete %d; want zero", creates, results, completes)
	}
}

func TestDirectAttemptedThenCrashIsUnknownNotFailed(t *testing.T) {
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
			reqID := "3323456789abcdef0123456789abcdef"
			if _, err := h.submitDirect(reqID, directRequest(d), []tools.Decision{d}, nil); err != nil {
				t.Fatal(err)
			}
			id := "direct-" + reqID
			h.waitStatus(id, Sending)
			h.waitAttempted(id)
			h.stop()
			h.svc.Wait()
			h.orca.hold, h.orca.honorCtx = nil, false
			if len(h.orca.sent()) != 0 {
				t.Fatalf("the aborted send must not have been delivered: %+v", h.orca.sent())
			}
			tc.change(h)
			h.restart()
			view := h.waitStatus(id, Completed)
			if len(view.Results) != 1 || view.Results[0].Outcome != OutcomeUnknown {
				t.Fatalf("results = %+v, want unknown", view.Results)
			}
			if tc.error != "" && !strings.Contains(view.Results[0].Error, tc.error) {
				t.Fatalf("result error = %q, want %q", view.Results[0].Error, tc.error)
			}
			if len(h.orca.sent()) != 0 {
				t.Fatalf("nothing may be sent after a crash with a changed/refused card: %+v", h.orca.sent())
			}
			if q := h.svc.QuestionDecision(botA, 12, "e100"); q == nil || q.Status != OutcomeUnknown || q.Open() {
				t.Fatalf("question = %+v, want unknown and closed", q)
			}
		})
	}
}

func TestDirectRecordIsPrunedAfterRetention(t *testing.T) {
	h := newHarness(t)
	d := decision(botA, 12, "e100", "Yes")
	reqID := "4423456789abcdef0123456789abcdef"
	if _, err := h.submitDirect(reqID, directRequest(d), []tools.Decision{d}, nil); err != nil {
		t.Fatal(err)
	}
	id := "direct-" + reqID
	h.waitStatus(id, Completed)
	h.clock.Advance(Retention + time.Minute)
	h.restart()
	if _, ok, err := h.repeatDirect(reqID, directRequest(d)); ok || err != nil {
		t.Fatalf("repeat after retention = ok=%v err=%v, want gone", ok, err)
	}
	if _, ok := h.svc.Status(id); ok {
		t.Fatal("a direct record past the retention must be pruned")
	}
	if got := len(h.orca.sent()); got != 1 {
		t.Fatalf("sends = %d, want 1", got)
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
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
