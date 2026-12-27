// Package decisions is the Orca device's decide: it freezes the owner's
// answers in Agent Auth, watches each approval, and sends the answers to the
// bots once the owner approves, from the operation Agent Auth returned and
// never from a caller's arguments (design §4.2).
//
// State lives in one file in the daemon's state directory: every approval not
// yet finished (so a restart resumes it), the record of which questions were
// decided (so one question is not decided twice through decide), and the
// relay's retry keys of first calls (so a retried call returns the same
// approval).
package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/approval"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// FileName is the state file in the daemon's state directory.
const FileName = "orca-decisions.json"

// Defaults (design §4.2).
const (
	DefaultTTL          = 900 * time.Second
	DefaultPollInterval = 2 * time.Second
	// Retention keeps finished approvals, and so the record of decided
	// questions, as long as the relay keeps messages.
	Retention = 7 * 24 * time.Hour
	// RequestMemory is how long a first call's relay request_id maps to its
	// approval (protocol/README.md "Device tools").
	RequestMemory = 10 * time.Minute
	// sendConcurrency is how many hand-offs one approval sends at once.
	sendConcurrency = 2
	// readGrace is how long after expiry an executor keeps trying to read a
	// pending approval it could not read before giving it up as expired.
	readGrace = time.Minute
	// reportAttempts bounds the retries of the Agent Auth completion.
	reportAttempts = 5
	// readRetryMax caps the wait between reads of a bot Orca could not read
	// when an approval came in.
	readRetryMax = 5 * time.Minute
	// agentAuthRetention is how long Agent Auth keeps a request, counted from
	// its id's time, and accepts its completion.
	agentAuthRetention = 24 * time.Hour
	// readGiveUpMargin ends the wait for an unreadable bot before that
	// retention ends, so the completion still lands.
	readGiveUpMargin = 10 * time.Minute
)

// Status is an approval's state as the device records it.
type Status string

// The approval states.
const (
	Pending   Status = "pending"
	Sending   Status = "sending"
	Completed Status = "completed"
	Denied    Status = "denied"
	Expired   Status = "expired"
)

// Outcomes of one decision once its approval was approved. Failed means Orca
// refused the send, so nothing reached the bot; unknown means the send may
// have reached it, so the question stays closed.
const (
	OutcomeSent    = "sent"
	OutcomeStale   = "stale"
	OutcomeFailed  = "failed"
	OutcomeUnknown = "unknown"
)

// sendAttempts bounds the sends of one decision whose outcome stays unknown;
// each repeat carries the same --retry-request, so Orca replays a send it took.
const sendAttempts = 3

// AuthPort is the Agent Auth machine API (*approval.Client).
type AuthPort interface {
	Create(ctx context.Context, id string, op approval.Operation) (string, error)
	Result(ctx context.Context, id string) (approval.State, error)
	Complete(ctx context.Context, id, result string) error
}

// OrcaPort is what the executor needs from Orca: the live items, to skip a
// question that changed, and the send.
type OrcaPort interface {
	ItemList(ctx context.Context, bot orca.Bot, statuses []string, limit int) (orca.ItemPage, error)
	SendDetailed(ctx context.Context, req orca.SendRequest) (orca.SendResult, error)
}

// Options configures the service.
type Options struct {
	// Path is the state file.
	Path string
	Auth AuthPort
	Orca OrcaPort
	// Resolve finds a bot by id where Orca lists it (name and server).
	Resolve func(ctx context.Context, botID string) (orca.Bot, error)
	// Approver is the owner's Access subject, the only human who may decide.
	Approver     string
	TTL          time.Duration
	PollInterval time.Duration
	Now          func() time.Time
	NewID        func(time.Time) string
	Log          func(format string, args ...any)
}

// Result is the outcome of one decision.
type Result struct {
	Bot       string `json:"bot"`
	Item      int    `json:"item"`
	Outcome   string `json:"outcome"`
	MessageID string `json:"message_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// DirectStatus is a direct answer's answer to the caller: the record's
// status (sending or completed) and the results recorded so far.
type DirectStatus struct {
	Status  Status   `json:"status"`
	Results []Result `json:"results"`
}

// Approval is one decide commit and what became of it. Times are Unix ms.
type Approval struct {
	ID        string `json:"approval_id"`
	URL       string `json:"approval_url"`
	CreatedAt int64  `json:"created_at"`
	ExpiresAt int64  `json:"expires_at"`
	UpdatedAt int64  `json:"updated_at"`
	Caller    string `json:"caller"`
	// Input is the canonical input frozen in Agent Auth.
	Input  string `json:"input"`
	Status Status `json:"status"`
	// Operation is the copy saved when Agent Auth first read approved. It is
	// the only thing ever sent from.
	Operation *approval.Operation `json:"operation,omitempty"`
	Results   []Result            `json:"results,omitempty"`
	// Attempted lists the decisions ("<bot>/<item>") whose send was started,
	// written before the first send: a resumed executor that cannot confirm
	// such a send records it as unknown, never as failed or stale.
	Attempted []string `json:"attempted,omitempty"`
	// Reported says Agent Auth accepted the completion.
	Reported bool `json:"reported,omitempty"`

	decisions []tools.Decision
}

type requestRef struct {
	Key        string `json:"key"`
	ApprovalID string `json:"approval_id"`
	At         int64  `json:"at"`
}

type stateFile struct {
	Approvals []*Approval  `json:"approvals"`
	Requests  []requestRef `json:"requests"`
}

// Service is the decide state and its executors.
type Service struct {
	opts Options

	mu        sync.Mutex
	approvals map[string]*Approval
	requests  map[string]requestRef
	running   map[string]bool
	// claimed holds the request ids of direct first calls in progress.
	claimed map[string]bool
	ctx       context.Context
	wg        sync.WaitGroup
}

// AlreadyDecided refuses a decision on a question another approval holds.
type AlreadyDecided struct {
	ApprovalID string
	Item       int
	BotName    string
}

func (e *AlreadyDecided) Error() string {
	return fmt.Sprintf("item %d of %s already has a decision waiting or sent (approval %s).", e.Item, e.BotName, e.ApprovalID)
}

// ErrInFlight is a retried first call that arrived while the first was still
// creating its approval or its direct record.
var ErrInFlight = errors.New("the first call with this request_id is still in progress; retry")

// ErrDirectMismatch refuses a repeat of a direct send with other decisions.
var ErrDirectMismatch = errors.New("this send key already sent other answers; read the screen again")

// TooLargeError is a direct send whose canonical input is over the limit.
type TooLargeError struct{ Err error }

func (e *TooLargeError) Error() string { return e.Err.Error() }
func (e *TooLargeError) Unwrap() error { return e.Err }

// New loads the state file. A state file that cannot be read is an error, not
// an empty state: forgetting it could let a question be decided twice.
func New(opts Options) (*Service, error) {
	if opts.Path == "" || opts.Auth == nil || opts.Orca == nil || opts.Resolve == nil {
		return nil, errors.New("decisions: path, Agent Auth, Orca and a bot resolver are required")
	}
	if strings.TrimSpace(opts.Approver) == "" {
		return nil, errors.New("decisions: an approver is required")
	}
	if opts.TTL <= 0 {
		opts.TTL = DefaultTTL
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewID == nil {
		opts.NewID = approval.NewRequestID
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	s := &Service{opts: opts, approvals: map[string]*Approval{}, requests: map[string]requestRef{}, running: map[string]bool{}, claimed: map[string]bool{}}
	raw, err := os.ReadFile(opts.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("decisions: read %s: %w", opts.Path, err)
	default:
		var file stateFile
		if err := json.Unmarshal(raw, &file); err != nil {
			return nil, fmt.Errorf("decisions: %s is not readable: %w", opts.Path, err)
		}
		for _, a := range file.Approvals {
			// Direct records keep their batch in Input in the same canonical
			// form (Operation.Tool is AnswerOperation), so they load as-is.
			input, err := tools.ParseInput(a.Input)
			if err != nil {
				return nil, fmt.Errorf("decisions: approval %s in %s: %w", a.ID, opts.Path, err)
			}
			a.decisions = input.Decisions
			s.approvals[a.ID] = a
		}
		for _, r := range file.Requests {
			s.requests[r.Key] = r
		}
	}
	return s, nil
}

// Start prunes old records and resumes every approval that has not finished.
// Executors stop when ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.pruneLocked()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("decide: state file not written: %v", err)
	}
	var resume []string
	for id, a := range s.approvals {
		if a.Status == Pending || a.Status == Sending || (a.Status == Completed && !a.Reported) {
			resume = append(resume, id)
		}
	}
	s.mu.Unlock()
	sort.Strings(resume)
	for _, id := range resume {
		s.opts.Log("decide: resuming approval %s", id)
		s.start(id)
	}
}

// Wait blocks until every executor has returned (tests).
func (s *Service) Wait() { s.wg.Wait() }

// Submission is what a first decide call returns.
type Submission struct {
	ApprovalID  string
	ApprovalURL string
	ExpiresAt   int64
	Decisions   []tools.Decision
}

// Repeat returns the submission of an earlier first call with the same
// caller and relay request_id, if one is remembered.
func (s *Service) Repeat(caller, requestID string) (Submission, bool, error) {
	if requestID == "" {
		return Submission{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repeatLocked(requestKey(caller, requestID))
}

func (s *Service) repeatLocked(key string) (Submission, bool, error) {
	ref, ok := s.requests[key]
	if !ok {
		return Submission{}, false, nil
	}
	a, ok := s.approvals[ref.ApprovalID]
	if !ok {
		return Submission{}, false, nil
	}
	if a.URL == "" {
		return Submission{}, true, ErrInFlight
	}
	return submissionOf(a), true, nil
}

// Submit reserves the decisions' questions, freezes the decisions in Agent
// Auth and starts the approval's executor. It sends nothing. The check that no
// other approval holds a question and the reservation happen under one lock, so
// two calls at once cannot both pass.
func (s *Service) Submit(ctx context.Context, caller, requestID string, decisions []tools.Decision, input string) (Submission, error) {
	key := requestKey(caller, requestID)
	s.mu.Lock()
	if requestID != "" {
		if sub, ok, err := s.repeatLocked(key); ok {
			s.mu.Unlock()
			return sub, err
		}
	}
	for _, d := range decisions {
		if holder := s.holderLocked(d.Key()); holder != nil {
			s.mu.Unlock()
			return Submission{}, &AlreadyDecided{ApprovalID: holder.ID, Item: d.Item, BotName: d.BotName}
		}
	}
	now := s.opts.Now()
	a := &Approval{
		ID: s.opts.NewID(now), CreatedAt: now.UnixMilli(), ExpiresAt: now.Add(s.opts.TTL).UnixMilli(),
		UpdatedAt: now.UnixMilli(), Caller: caller, Input: input, Status: Pending, decisions: decisions,
	}
	s.approvals[a.ID] = a
	if requestID != "" {
		s.requests[key] = requestRef{Key: key, ApprovalID: a.ID, At: now.UnixMilli()}
	}
	if err := s.persistLocked(); err != nil {
		s.forgetLocked(a.ID, key)
		s.mu.Unlock()
		return Submission{}, err
	}
	s.mu.Unlock()

	url, err := s.opts.Auth.Create(ctx, a.ID, approval.Operation{
		Tool: tools.DecideOperation, Input: input, Approver: s.opts.Approver, ExpiresAt: a.ExpiresAt,
	})

	s.mu.Lock()
	if err != nil {
		// Nothing watches an approval it does not track, and only the
		// executor sends, so forgetting it sends nothing.
		s.forgetLocked(a.ID, key)
		if perr := s.persistLocked(); perr != nil {
			s.opts.Log("decide: state file not written: %v", perr)
		}
		s.mu.Unlock()
		return Submission{}, fmt.Errorf("agent auth: %w", err)
	}
	a.URL = url
	if err := s.persistLocked(); err != nil {
		s.opts.Log("decide: state file not written: %v", err)
	}
	sub := submissionOf(a)
	s.mu.Unlock()
	s.start(a.ID)
	return sub, nil
}

// Direct record ids cannot collide with an Agent Auth request id.
func directID(requestID string) string { return "direct-" + requestID }

// StartDirect begins a direct call. When request_id already has a record,
// it returns that record's status (found): a repeat, which never re-validates
// against Orca, sends, or changes the record; the request's cards must match
// it. Otherwise it claims request_id for this call until release is called, so
// no other call can create its record meanwhile, and a call that fails before
// SubmitDirect has sent nothing under that request_id. A second first call
// while the claim is held gets ErrInFlight.
func (s *Service) StartDirect(requestID string, request []tools.DecisionArg) (status DirectStatus, found bool, release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a, ok := s.approvals[directID(requestID)]; ok {
		st, err := repeatDirectLocked(a, request)
		return st, true, nil, err
	}
	if s.claimed[requestID] {
		return DirectStatus{}, false, nil, ErrInFlight
	}
	s.claimed[requestID] = true
	return DirectStatus{}, false, func() {
		s.mu.Lock()
		delete(s.claimed, requestID)
		s.mu.Unlock()
	}, nil
}

// SubmitDirect creates the direct record of request_id and starts its send.
// The caller holds request_id's claim from StartDirect. checked are the
// live-checked cards; stale are the per-card stale results found before the
// lock. Under the lock it turns cards held by another record into failed
// results, persists the new record before sending, and returns the pre-filled
// results as the sending status. With nothing sendable it creates no record
// and returns completed.
func (s *Service) SubmitDirect(caller, requestID string, checked []tools.Decision, stale []Result) (DirectStatus, error) {
	id := directID(requestID)
	s.mu.Lock()
	results := make([]Result, 0, len(stale)+len(checked))
	for _, r := range stale {
		results = append(results, Result{Bot: r.Bot, Item: r.Item, Outcome: r.Outcome, Error: r.Error})
	}
	batch := make([]tools.Decision, 0, len(checked))
	for _, d := range checked {
		if holder := s.holderLocked(d.Key()); holder != nil {
			message := (&AlreadyDecided{ApprovalID: holder.ID, Item: d.Item, BotName: d.BotName}).Error()
			results = append(results, Result{Bot: d.Bot, Item: d.Item, Outcome: OutcomeFailed, Error: message})
			continue
		}
		batch = append(batch, d)
	}
	if len(batch) == 0 {
		s.mu.Unlock()
		return DirectStatus{Status: Completed, Results: results}, nil
	}
	input, err := tools.CanonicalInput(tools.DecideInput{Caller: caller, Decisions: batch})
	if err != nil {
		s.mu.Unlock()
		return DirectStatus{}, &TooLargeError{Err: err}
	}
	now := s.opts.Now()
	a := &Approval{
		ID: id, CreatedAt: now.UnixMilli(), ExpiresAt: now.UnixMilli(), UpdatedAt: now.UnixMilli(),
		Caller: caller, Input: input, Status: Sending,
		Operation: &approval.Operation{Tool: tools.AnswerOperation, Input: input},
		Results:   results, Reported: true, decisions: batch,
	}
	s.approvals[id] = a
	if err := s.persistLocked(); err != nil {
		delete(s.approvals, id)
		s.mu.Unlock()
		return DirectStatus{}, err
	}
	out := DirectStatus{Status: Sending, Results: append([]Result{}, results...)}
	s.mu.Unlock()
	s.start(id)
	return out, nil
}

func repeatDirectLocked(a *Approval, request []tools.DecisionArg) (DirectStatus, error) {
	if !sameDirectRequest(a, request) {
		return DirectStatus{}, ErrDirectMismatch
	}
	status := Sending
	if a.Status == Completed {
		status = Completed
	}
	return DirectStatus{Status: status, Results: append([]Result{}, a.Results...)}, nil
}

type directCard struct {
	event string
	exact bool
}

func directCardKey(bot string, item int) string {
	return fmt.Sprintf("%s/%d", strings.ToLower(bot), item)
}

// sameDirectRequest compares the request's (bot, item, question_event) set
// with the record's: batch decisions keep their exact event, and pre-filled
// stale/failed results (which store no event) match by bot and item.
func sameDirectRequest(a *Approval, request []tools.DecisionArg) bool {
	cards := make(map[string]directCard, len(a.decisions)+len(a.Results))
	for _, d := range a.decisions {
		cards[directCardKey(d.Bot, d.Item)] = directCard{event: d.QuestionEvent, exact: true}
	}
	for _, r := range a.Results {
		key := directCardKey(r.Bot, r.Item)
		if _, ok := cards[key]; ok {
			continue
		}
		cards[key] = directCard{}
	}
	if len(cards) != len(request) {
		return false
	}
	seen := make(map[string]bool, len(request))
	for _, d := range request {
		key := directCardKey(d.Bot, d.Item)
		card, ok := cards[key]
		if !ok || seen[key] {
			return false
		}
		if card.exact && d.QuestionEvent != card.event {
			return false
		}
		seen[key] = true
	}
	return true
}

func (s *Service) forgetLocked(id, key string) {
	delete(s.approvals, id)
	if ref, ok := s.requests[key]; ok && ref.ApprovalID == id {
		delete(s.requests, key)
	}
}

// holderLocked is the approval that keeps the question closed: one whose
// decision on it is pending, being sent or sent.
func (s *Service) holderLocked(key string) *Approval {
	for _, a := range s.approvals {
		for _, d := range a.decisions {
			if d.Key() != key {
				continue
			}
			if view := questionStatus(a, d); !(tools.QuestionDecision{Status: view}).Open() {
				return a
			}
		}
	}
	return nil
}

// questionStatus is one decision's state within its approval.
func questionStatus(a *Approval, d tools.Decision) string {
	switch a.Status {
	case Pending:
		return "pending"
	case Denied:
		return "denied"
	case Expired:
		return "expired"
	}
	for _, r := range a.Results {
		if strings.EqualFold(r.Bot, d.Bot) && r.Item == d.Item {
			return r.Outcome
		}
	}
	if a.Status == Sending {
		return "sending"
	}
	return OutcomeFailed
}

// QuestionDecision is the newest record of a decision on this question, or
// nil.
func (s *Service) QuestionDecision(bot string, item int, event string) *tools.QuestionDecision {
	key := tools.QuestionKey(bot, item, event)
	s.mu.Lock()
	defer s.mu.Unlock()
	var newest *Approval
	var decision tools.Decision
	for _, a := range s.approvals {
		for _, d := range a.decisions {
			if d.Key() == key && (newest == nil || a.CreatedAt > newest.CreatedAt) {
				newest, decision = a, d
			}
		}
	}
	if newest == nil {
		return nil
	}
	view := &tools.QuestionDecision{
		ApprovalID: newest.ID,
		Status:     questionStatus(newest, decision),
		At:         tools.FormatTime(time.UnixMilli(newest.UpdatedAt)),
		Answers:    decision.Answers,
	}
	if newest.Status == Pending {
		view.ApprovalURL = newest.URL
		view.ExpiresAt = tools.FormatTime(time.UnixMilli(newest.ExpiresAt))
	}
	return view
}

// StatusView is decide's answer for an approval id.
type StatusView struct {
	ApprovalID  string           `json:"approval_id"`
	Status      Status           `json:"status"`
	ApprovalURL string           `json:"approval_url,omitempty"`
	ExpiresAt   string           `json:"expires_at"`
	Decisions   []tools.Decision `json:"decisions"`
	Results     []Result         `json:"results"`
}

// Status reports an approval. It changes nothing.
func (s *Service) Status(id string) (StatusView, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.approvals[id]
	if !ok {
		return StatusView{}, false
	}
	view := StatusView{
		ApprovalID: a.ID, Status: a.Status, ExpiresAt: tools.FormatTime(time.UnixMilli(a.ExpiresAt)),
		Decisions: a.decisions, Results: append([]Result{}, a.Results...),
	}
	if a.Status == Pending {
		view.ApprovalURL = a.URL
	}
	return view, true
}

func submissionOf(a *Approval) Submission {
	return Submission{ApprovalID: a.ID, ApprovalURL: a.URL, ExpiresAt: a.ExpiresAt, Decisions: a.decisions}
}

func requestKey(caller, requestID string) string { return caller + "\x00" + requestID }

// start runs the approval's executor once.
func (s *Service) start(id string) {
	s.mu.Lock()
	if s.running[id] {
		s.mu.Unlock()
		return
	}
	s.running[id] = true
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer func() {
			s.mu.Lock()
			delete(s.running, id)
			s.mu.Unlock()
		}()
		s.run(ctx, id)
	}()
}

// run is one approval's executor: the only code that sends for it.
func (s *Service) run(ctx context.Context, id string) {
	for ctx.Err() == nil {
		s.mu.Lock()
		a, ok := s.approvals[id]
		var status Status
		var reported bool
		if ok {
			status, reported = a.Status, a.Reported
		}
		s.mu.Unlock()
		switch {
		case !ok:
			return
		case status == Pending:
			if !s.watch(ctx, id) {
				return
			}
		case status == Sending:
			s.send(ctx, id)
		case status == Completed && !reported:
			s.report(ctx, id)
			return
		default:
			return
		}
	}
}

// watch reads Agent Auth until the approval is decided or expired. It returns
// false only when ctx ended.
func (s *Service) watch(ctx context.Context, id string) bool {
	s.mu.Lock()
	expiresAt := s.approvals[id].ExpiresAt
	input := s.approvals[id].Input
	s.mu.Unlock()
	failing := false
	for {
		state, err := s.opts.Auth.Result(ctx, id)
		if ctx.Err() != nil {
			return false
		}
		if err == nil {
			failing = false
			switch state.Status {
			case approval.Approved:
				op := state.Operation
				if op == nil || op.Tool != tools.DecideOperation || op.Input != input {
					s.opts.Log("decide: approval %s came back with an operation this device did not create; nothing is sent", id)
					s.setStatus(id, Denied)
					return true
				}
				// The saved copy comes first: after expiry Agent Auth no
				// longer returns the operation, and a restart sends from it.
				s.mu.Lock()
				a := s.approvals[id]
				copied := *op
				a.Operation = &copied
				a.Status = Sending
				a.UpdatedAt = s.opts.Now().UnixMilli()
				err := s.persistLocked()
				s.mu.Unlock()
				if err != nil {
					s.opts.Log("decide: approval %s approved but the state file was not written (%v); sending anyway from memory", id, err)
				}
				return true
			case approval.Denied:
				s.setStatus(id, Denied)
				return true
			case approval.Expired:
				s.setStatus(id, Expired)
				return true
			case approval.Completed:
				// Only this device completes its requests: an earlier run
				// finished but did not record it.
				s.mu.Lock()
				a := s.approvals[id]
				a.Status, a.Reported, a.UpdatedAt = Completed, true, s.opts.Now().UnixMilli()
				_ = s.persistLocked()
				s.mu.Unlock()
				return true
			}
		} else {
			if !failing {
				s.opts.Log("decide: reading approval %s failed (retrying): %v", id, err)
			}
			failing = true
			if s.opts.Now().UnixMilli() >= expiresAt+readGrace.Milliseconds() {
				s.opts.Log("decide: approval %s could not be read before it expired; nothing is sent", id)
				s.setStatus(id, Expired)
				return true
			}
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(s.opts.PollInterval):
		}
	}
}

func (s *Service) setStatus(id string, status Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.approvals[id]
	a.Status = status
	a.UpdatedAt = s.opts.Now().UnixMilli()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("decide: state file not written: %v", err)
	}
}

// send sends one hand-off per decision of the saved operation that has no
// outcome yet: a resumed approval skips what it already sent, and the same
// --retry-request id makes Orca replay a send it already accepted.
func (s *Service) send(ctx context.Context, id string) {
	s.mu.Lock()
	a := s.approvals[id]
	if a.Operation == nil {
		// No saved copy means nothing was sent, and nothing else is sent from.
		a.Status, a.UpdatedAt = Expired, s.opts.Now().UnixMilli()
		_ = s.persistLocked()
		s.mu.Unlock()
		s.opts.Log("decide: approval %s has no saved operation; nothing is sent", id)
		return
	}
	opInput := a.Operation.Input
	fromBriefing := a.Operation.Tool == tools.AnswerOperation
	done := map[string]bool{}
	for _, r := range a.Results {
		done[fmt.Sprintf("%s/%d", strings.ToLower(r.Bot), r.Item)] = true
	}
	s.mu.Unlock()

	input, err := tools.ParseInput(opInput)
	if err != nil {
		s.opts.Log("decide: approval %s: %v; nothing is sent", id, err)
		s.finish(id)
		return
	}
	var remaining []tools.Decision
	for _, d := range input.Decisions {
		if !done[fmt.Sprintf("%s/%d", d.Bot, d.Item)] {
			remaining = append(remaining, d)
		}
	}

	// A bot Orca cannot read now (its server offline) does not use up the
	// approval: its decisions wait, still reserved and shown as sending, and
	// are checked against the live item right before they are sent, as any
	// other. Only past giveUp do they get a failed (or unknown) outcome.
	s.mu.Lock()
	giveUp := time.UnixMilli(a.CreatedAt).Add(agentAuthRetention - readGiveUpMargin)
	s.mu.Unlock()
	delay := s.opts.PollInterval
	logged := false
	for len(remaining) > 0 {
		live := s.liveItems(ctx, remaining)
		if ctx.Err() != nil {
			return
		}
		waitForRead := s.opts.Now().Before(giveUp)
		var ready, waiting []tools.Decision
		for _, d := range remaining {
			if live[d.Bot].err != nil && waitForRead {
				waiting = append(waiting, d)
			} else {
				ready = append(ready, d)
			}
		}
		s.sendAll(ctx, id, ready, live, fromBriefing)
		if ctx.Err() != nil {
			return
		}
		if len(waiting) == 0 {
			break
		}
		if !logged {
			s.opts.Log("decide: approval %s: Orca could not be read for %d decision(s) (%v); they wait and are retried until %s",
				id, len(waiting), live[waiting[0].Bot].err, giveUp.UTC().Format(time.RFC3339))
			logged = true
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if delay *= 2; delay > readRetryMax {
			delay = readRetryMax
		}
		remaining = waiting
	}
	s.finish(id)
}

// sendAll sends decisions two at a time and records each outcome.
func (s *Service) sendAll(ctx context.Context, id string, decisions []tools.Decision, live map[string]liveBot, fromBriefing bool) {
	sem := make(chan struct{}, sendConcurrency)
	var wg sync.WaitGroup
	for _, d := range decisions {
		wg.Add(1)
		go func(d tools.Decision) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			result := s.sendOne(ctx, id, d, live[d.Bot], fromBriefing)
			if ctx.Err() != nil && result.Outcome != OutcomeSent {
				// Stopped mid-send: record nothing, so the resumed executor
				// sends again with the same retry key.
				return
			}
			s.record(id, result)
		}(d)
	}
	wg.Wait()
}

type liveBot struct {
	bot   orca.Bot
	items map[int]orca.Item
	err   error
}

func (s *Service) liveItems(ctx context.Context, decisions []tools.Decision) map[string]liveBot {
	out := map[string]liveBot{}
	for _, d := range decisions {
		if _, ok := out[d.Bot]; ok {
			continue
		}
		bot, err := s.opts.Resolve(ctx, d.Bot)
		if err != nil {
			out[d.Bot] = liveBot{err: err}
			continue
		}
		page, err := s.opts.Orca.ItemList(ctx, bot, []string{"needs_you"}, tools.MaxLimit)
		if err != nil {
			out[d.Bot] = liveBot{bot: bot, err: err}
			continue
		}
		items := make(map[int]orca.Item, len(page.Items))
		for _, item := range page.Items {
			items[item.Number] = item
		}
		out[d.Bot] = liveBot{bot: bot, items: items}
	}
	return out
}

func (s *Service) sendOne(ctx context.Context, id string, d tools.Decision, live liveBot, fromBriefing bool) Result {
	result := Result{Bot: d.Bot, Item: d.Item}
	// A send started by an earlier run may have reached the bot. Whatever
	// stops this run from confirming it is then unknown, not failed or stale.
	maybeSent := s.attempted(id, d)
	unconfirmed := func(outcome, message string) Result {
		if maybeSent {
			outcome = OutcomeUnknown
		}
		result.Outcome, result.Error = outcome, message
		return result
	}
	if live.err != nil {
		return unconfirmed(OutcomeFailed, live.err.Error())
	}
	item, ok := live.items[d.Item]
	if !ok || item.Question == nil || item.Question.EventID != d.QuestionEvent {
		return unconfirmed(OutcomeStale, "")
	}
	if s.sentByAnother(d, id) {
		return unconfirmed(OutcomeStale, "")
	}
	subject, body := tools.DecisionMessage(id, d, fromBriefing)
	req := orca.SendRequest{
		BotUUID: d.Bot, Subject: subject, Body: body, Item: d.Item,
		IdempotencyKey: fmt.Sprintf("%s/%s/%s/%d", tools.DecideOperation, id, d.Bot, d.Item),
	}
	if err := s.markAttempted(id, d); err != nil {
		// Without the mark a crash could later read this send as failed.
		return Result{Bot: d.Bot, Item: d.Item, Outcome: OutcomeFailed, Error: "state file not written, so nothing was sent: " + err.Error()}
	}
	var err error
	for attempt := 1; attempt <= sendAttempts; attempt++ {
		var sent orca.SendResult
		sent, err = s.opts.Orca.SendDetailed(ctx, req)
		switch {
		case err == nil:
			result.Outcome, result.MessageID = OutcomeSent, sent.MessageID
			return result
		case orca.OutcomeOf(err) == orca.OutcomeRefused:
			// A refusal after an unknown attempt does not prove the first
			// one never arrived.
			return unconfirmed(OutcomeFailed, err.Error())
		}
		maybeSent = true
		if attempt == sendAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return unconfirmed(OutcomeUnknown, err.Error())
		case <-time.After(time.Duration(attempt) * s.opts.PollInterval):
		}
	}
	return unconfirmed(OutcomeUnknown, err.Error())
}

func attemptKey(d tools.Decision) string { return fmt.Sprintf("%s/%d", strings.ToLower(d.Bot), d.Item) }

func (s *Service) attempted(id string, d tools.Decision) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range s.approvals[id].Attempted {
		if key == attemptKey(d) {
			return true
		}
	}
	return false
}

func (s *Service) markAttempted(id string, d tools.Decision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.approvals[id]
	for _, key := range a.Attempted {
		if key == attemptKey(d) {
			return nil
		}
	}
	a.Attempted = append(a.Attempted, attemptKey(d))
	if err := s.persistLocked(); err != nil {
		a.Attempted = a.Attempted[:len(a.Attempted)-1]
		return err
	}
	return nil
}

// sentByAnother reports whether another approval already sent (or is
// sending) an answer to this question.
func (s *Service) sentByAnother(d tools.Decision, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.approvals {
		if a.ID == id {
			continue
		}
		for _, other := range a.decisions {
			if other.Key() == d.Key() {
				if status := questionStatus(a, other); status == OutcomeSent || status == OutcomeUnknown || status == "sending" {
					return true
				}
			}
		}
	}
	return false
}

func (s *Service) record(id string, r Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := s.approvals[id]
	a.Results = append(a.Results, r)
	a.UpdatedAt = s.opts.Now().UnixMilli()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("decide: state file not written: %v", err)
	}
}

func (s *Service) finish(id string) {
	s.mu.Lock()
	a := s.approvals[id]
	a.Status = Completed
	a.UpdatedAt = s.opts.Now().UnixMilli()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("decide: state file not written: %v", err)
	}
	s.mu.Unlock()
}

// report completes the Agent Auth request with the per-item outcomes. Agent
// Auth accepts the completion of an approved request until its retention ends,
// so a late completion is fine; a failed one is retried at the next start.
func (s *Service) report(ctx context.Context, id string) {
	s.mu.Lock()
	results := append([]Result{}, s.approvals[id].Results...)
	s.mu.Unlock()
	raw, _ := json.Marshal(struct {
		Results []Result `json:"results"`
	}{Results: results})
	delay := s.opts.PollInterval
	for attempt := 1; attempt <= reportAttempts; attempt++ {
		err := s.opts.Auth.Complete(ctx, id, string(raw))
		if err == nil {
			s.mu.Lock()
			a := s.approvals[id]
			a.Reported = true
			a.UpdatedAt = s.opts.Now().UnixMilli()
			if perr := s.persistLocked(); perr != nil {
				s.opts.Log("decide: state file not written: %v", perr)
			}
			s.mu.Unlock()
			return
		}
		s.opts.Log("decide: completing approval %s in Agent Auth failed (attempt %d): %v", id, attempt, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay *= 2
	}
}

// pruneLocked drops finished approvals past the retention and request keys
// past their memory.
func (s *Service) pruneLocked() {
	now := s.opts.Now()
	for id, a := range s.approvals {
		finished := a.Status == Denied || a.Status == Expired || a.Status == Completed
		if finished && now.Sub(time.UnixMilli(a.UpdatedAt)) > Retention {
			delete(s.approvals, id)
		}
	}
	s.pruneRequestsLocked()
}

// persistLocked writes the whole state atomically (a temporary file renamed
// over the old one).
func (s *Service) persistLocked() error {
	s.pruneRequestsLocked()
	file := stateFile{Approvals: make([]*Approval, 0, len(s.approvals)), Requests: make([]requestRef, 0, len(s.requests))}
	for _, a := range s.approvals {
		file.Approvals = append(file.Approvals, a)
	}
	sort.Slice(file.Approvals, func(i, j int) bool { return file.Approvals[i].CreatedAt < file.Approvals[j].CreatedAt })
	for _, r := range s.requests {
		file.Requests = append(file.Requests, r)
	}
	sort.Slice(file.Requests, func(i, j int) bool { return file.Requests[i].At < file.Requests[j].At })
	raw, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.opts.Path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(s.opts.Path), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.opts.Path)
}

func (s *Service) pruneRequestsLocked() {
	now := s.opts.Now()
	for key, r := range s.requests {
		if now.Sub(time.UnixMilli(r.At)) > RequestMemory {
			delete(s.requests, key)
		}
	}
}
