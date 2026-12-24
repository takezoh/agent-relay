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
	f.completions[id] = result
	return nil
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
