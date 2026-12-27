// Package answers sends the owner's answers, chosen on Agent Briefing's screen,
// to the bots (design §4.2). One record per send, keyed by the relay's
// request_id: it is written before anything is sent, holds each question it
// answers so the question is not answered twice, and is resumed after a
// restart with the same retry keys, so Orca replays a send it already took.
//
// The records live in one file in the daemon's state directory.
package answers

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

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// FileName is the state file in the daemon's state directory.
const FileName = "orca-decisions.json"

// DefaultPollInterval is the base of the waits between retries.
const DefaultPollInterval = 2 * time.Second

const (
	// Retention keeps finished records, and so the questions they hold, as
	// long as the relay keeps messages.
	Retention = 7 * 24 * time.Hour
	// sendConcurrency is how many hand-offs one record sends at once.
	sendConcurrency = 2
	// readRetryMax caps the wait between reads of a bot Orca cannot read.
	readRetryMax = 5 * time.Minute
	// readGiveUp is how long decisions for a bot Orca cannot read wait before
	// they fail.
	readGiveUp = 24 * time.Hour
	// sendAttempts bounds the sends of one decision whose outcome stays
	// unknown; each repeat carries the same --retry-request.
	sendAttempts = 3
	// sendIDPrefix starts the id of every send record.
	sendIDPrefix = "direct-"
	// retryKeyPrefix starts every send's retry key; a send resumed after a
	// restart must derive the key it was first sent with.
	retryKeyPrefix = "orca.decide"
)

// Status is a record's state.
type Status string

// The record states.
const (
	Sending   Status = "sending"
	Completed Status = "completed"
)

// Outcomes of one decision. Failed means it was not sent; unknown means the
// send may have reached the bot, so the question stays closed.
const (
	OutcomeSent    = "sent"
	OutcomeStale   = "stale"
	OutcomeFailed  = "failed"
	OutcomeUnknown = "unknown"
)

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
	Orca OrcaPort
	// Resolve finds a bot by id where Orca lists it (name and server).
	Resolve      func(ctx context.Context, botID string) (orca.Bot, error)
	PollInterval time.Duration
	Now          func() time.Time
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

// SendStatus is what a call learns of its send: the record's status (sending
// or completed) and the results recorded so far.
type SendStatus struct {
	Status  Status   `json:"status"`
	Results []Result `json:"results"`
}

// Record is one send and what became of it. Times are Unix ms. The file keeps
// the keys relayd has always written, so records written before stay readable.
type Record struct {
	ID        string `json:"approval_id"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
	// Input is what is sent: the caller and the checked decisions.
	Input   string   `json:"input"`
	Status  Status   `json:"status"`
	Results []Result `json:"results,omitempty"`
	// Attempted lists the decisions ("<bot>/<item>") whose send was started,
	// written before the first send: a resumed executor that cannot confirm
	// such a send records it as unknown, never as failed or stale.
	Attempted []string `json:"attempted,omitempty"`

	decisions []tools.Decision
}

type stateFile struct {
	Records []*Record `json:"approvals"`
}

// Service is the send records and their executors.
type Service struct {
	opts Options

	mu      sync.Mutex
	records map[string]*Record
	running map[string]bool
	// claimed holds the request ids of first calls in progress.
	claimed map[string]bool
	ctx     context.Context
	wg      sync.WaitGroup
}

// ErrInFlight is a retried first call that arrived while the first was still
// in progress.
var ErrInFlight = errors.New("the first call with this request_id is still in progress; retry")

// ErrMismatch refuses a repeat of a send with other decisions.
var ErrMismatch = errors.New("this send key already sent other answers; read the screen again")

// New loads the state file. A state file that cannot be read is an error, not
// an empty state: forgetting it could let a question be answered twice. A
// record that sent nothing and will send nothing is not kept; one still
// sending that is not a send record is closed, its unconfirmed decisions
// unknown, and is never sent from.
func New(opts Options) (*Service, error) {
	if opts.Path == "" || opts.Orca == nil || opts.Resolve == nil {
		return nil, errors.New("answers: path, Orca and a bot resolver are required")
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Log == nil {
		opts.Log = func(string, ...any) {}
	}
	s := &Service{opts: opts, records: map[string]*Record{}, running: map[string]bool{}, claimed: map[string]bool{}}
	raw, err := os.ReadFile(opts.Path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, fmt.Errorf("answers: read %s: %w", opts.Path, err)
	default:
		var file stateFile
		if err := json.Unmarshal(raw, &file); err != nil {
			return nil, fmt.Errorf("answers: %s is not readable: %w", opts.Path, err)
		}
		for _, r := range file.Records {
			if r.Status != Sending && r.Status != Completed {
				continue
			}
			input, err := tools.ParseInput(r.Input)
			if err != nil {
				return nil, fmt.Errorf("answers: record %s in %s: %w", r.ID, opts.Path, err)
			}
			r.decisions = input.Decisions
			if r.Status == Sending && !strings.HasPrefix(r.ID, sendIDPrefix) {
				closeUnsent(r, opts.Now())
			}
			s.records[r.ID] = r
		}
	}
	return s, nil
}

// closeUnsent completes a record without sending: each decision with no
// result may have been sent, so it is unknown.
func closeUnsent(r *Record, now time.Time) {
	done := map[string]bool{}
	for _, result := range r.Results {
		done[resultKey(result.Bot, result.Item)] = true
	}
	for _, d := range r.decisions {
		if !done[resultKey(d.Bot, d.Item)] {
			r.Results = append(r.Results, Result{Bot: d.Bot, Item: d.Item, Outcome: OutcomeUnknown})
		}
	}
	r.Status, r.UpdatedAt = Completed, now.UnixMilli()
}

// Start prunes old records and resumes every record still sending. Executors
// stop when ctx ends.
func (s *Service) Start(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.pruneLocked()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("answer: state file not written: %v", err)
	}
	var resume []string
	for id, r := range s.records {
		if r.Status == Sending {
			resume = append(resume, id)
		}
	}
	s.mu.Unlock()
	sort.Strings(resume)
	for _, id := range resume {
		s.opts.Log("answer: resuming send %s", id)
		s.start(id)
	}
}

// Wait blocks until every executor has returned (tests).
func (s *Service) Wait() { s.wg.Wait() }

func sendID(requestID string) string { return sendIDPrefix + requestID }

// Begin starts a call. When request_id already has a record, it returns that
// record's status (found): a repeat, which never re-validates against Orca,
// sends, or changes the record; the request's cards must match it. Otherwise
// it claims request_id for this call until release is called, so no other
// call can create its record meanwhile, and a call that fails before Submit
// has sent nothing under that request_id. A second first call while the claim
// is held gets ErrInFlight.
func (s *Service) Begin(requestID string, request []tools.DecisionArg) (status SendStatus, found bool, release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.records[sendID(requestID)]; ok {
		st, err := repeatLocked(r, request)
		return st, true, nil, err
	}
	if s.claimed[requestID] {
		return SendStatus{}, false, nil, ErrInFlight
	}
	s.claimed[requestID] = true
	return SendStatus{}, false, func() {
		s.mu.Lock()
		delete(s.claimed, requestID)
		s.mu.Unlock()
	}, nil
}

// Submit creates the record of request_id and starts its send. The caller
// holds request_id's claim from Begin. checked are the live-checked cards;
// stale are the per-card stale results found before the lock. Under the lock
// it turns cards held by another record into failed results, persists the new
// record before sending, and returns the pre-filled results as the sending
// status. With nothing sendable it creates no record and returns completed.
func (s *Service) Submit(caller, requestID string, checked []tools.Decision, stale []Result) (SendStatus, error) {
	id := sendID(requestID)
	s.mu.Lock()
	results := make([]Result, 0, len(stale)+len(checked))
	for _, r := range stale {
		results = append(results, Result{Bot: r.Bot, Item: r.Item, Outcome: r.Outcome, Error: r.Error})
	}
	batch := make([]tools.Decision, 0, len(checked))
	for _, d := range checked {
		if s.holderLocked(d.Key()) != nil {
			message := fmt.Sprintf("item %d of %s already has an answer being sent or sent.", d.Item, d.BotName)
			results = append(results, Result{Bot: d.Bot, Item: d.Item, Outcome: OutcomeFailed, Error: message})
			continue
		}
		batch = append(batch, d)
	}
	if len(batch) == 0 {
		s.mu.Unlock()
		return SendStatus{Status: Completed, Results: results}, nil
	}
	input, err := tools.CanonicalInput(tools.Input{Caller: caller, Decisions: batch})
	if err != nil {
		s.mu.Unlock()
		return SendStatus{}, err
	}
	now := s.opts.Now().UnixMilli()
	r := &Record{ID: id, CreatedAt: now, UpdatedAt: now, Input: input, Status: Sending, Results: results, decisions: batch}
	s.records[id] = r
	if err := s.persistLocked(); err != nil {
		delete(s.records, id)
		s.mu.Unlock()
		return SendStatus{}, err
	}
	out := SendStatus{Status: Sending, Results: append([]Result{}, results...)}
	s.mu.Unlock()
	s.start(id)
	return out, nil
}

func repeatLocked(r *Record, request []tools.DecisionArg) (SendStatus, error) {
	if !sameRequest(r, request) {
		return SendStatus{}, ErrMismatch
	}
	return SendStatus{Status: r.Status, Results: append([]Result{}, r.Results...)}, nil
}

func resultKey(bot string, item int) string {
	return fmt.Sprintf("%s/%d", strings.ToLower(bot), item)
}

type card struct {
	event string
	exact bool
}

// sameRequest compares the request's (bot, item, question_event) set with the
// record's: sent decisions keep their exact event, and pre-filled stale or
// failed results (which store no event) match by bot and item.
func sameRequest(r *Record, request []tools.DecisionArg) bool {
	cards := make(map[string]card, len(r.decisions)+len(r.Results))
	for _, d := range r.decisions {
		cards[resultKey(d.Bot, d.Item)] = card{event: d.QuestionEvent, exact: true}
	}
	for _, result := range r.Results {
		key := resultKey(result.Bot, result.Item)
		if _, ok := cards[key]; ok {
			continue
		}
		cards[key] = card{}
	}
	if len(cards) != len(request) {
		return false
	}
	seen := make(map[string]bool, len(request))
	for _, d := range request {
		key := resultKey(d.Bot, d.Item)
		c, ok := cards[key]
		if !ok || seen[key] {
			return false
		}
		if c.exact && d.QuestionEvent != c.event {
			return false
		}
		seen[key] = true
	}
	return true
}

// holderLocked is the record that keeps the question closed: one whose answer
// to it is being sent or was sent.
func (s *Service) holderLocked(key string) *Record {
	for _, r := range s.records {
		for _, d := range r.decisions {
			if d.Key() != key {
				continue
			}
			if view := questionStatus(r, d); !(tools.QuestionDecision{Status: view}).Open() {
				return r
			}
		}
	}
	return nil
}

// questionStatus is one decision's state within its record.
func questionStatus(r *Record, d tools.Decision) string {
	for _, result := range r.Results {
		if strings.EqualFold(result.Bot, d.Bot) && result.Item == d.Item {
			return result.Outcome
		}
	}
	if r.Status == Sending {
		return "sending"
	}
	return OutcomeFailed
}

// QuestionDecision is the newest record of an answer to this question, or nil.
func (s *Service) QuestionDecision(bot string, item int, event string) *tools.QuestionDecision {
	key := tools.QuestionKey(bot, item, event)
	s.mu.Lock()
	defer s.mu.Unlock()
	var newest *Record
	var decision tools.Decision
	for _, r := range s.records {
		for _, d := range r.decisions {
			if d.Key() == key && (newest == nil || r.CreatedAt > newest.CreatedAt) {
				newest, decision = r, d
			}
		}
	}
	if newest == nil {
		return nil
	}
	return &tools.QuestionDecision{
		Status:  questionStatus(newest, decision),
		At:      tools.FormatTime(time.UnixMilli(newest.UpdatedAt)),
		Answers: decision.Answers,
	}
}

// start runs the record's executor once.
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
		s.send(ctx, id)
	}()
}

// send is one record's executor, the only code that sends for it: one hand-off
// per decision with no outcome yet. A resumed record skips what it already
// sent, and the same --retry-request id makes Orca replay a send it accepted.
func (s *Service) send(ctx context.Context, id string) {
	s.mu.Lock()
	r := s.records[id]
	done := map[string]bool{}
	for _, result := range r.Results {
		done[resultKey(result.Bot, result.Item)] = true
	}
	var remaining []tools.Decision
	for _, d := range r.decisions {
		if !done[resultKey(d.Bot, d.Item)] {
			remaining = append(remaining, d)
		}
	}
	// A bot Orca cannot read now (its server offline) does not use the send
	// up: its decisions wait, still held and shown as sending, and are checked
	// against the live item right before they are sent, as any other. Only past
	// giveUp do they get a failed (or unknown) outcome.
	giveUp := time.UnixMilli(r.CreatedAt).Add(readGiveUp)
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
		s.sendAll(ctx, id, ready, live)
		if ctx.Err() != nil {
			return
		}
		if len(waiting) == 0 {
			break
		}
		if !logged {
			s.opts.Log("answer: send %s: Orca could not be read for %d decision(s) (%v); they wait and are retried until %s",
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
func (s *Service) sendAll(ctx context.Context, id string, decisions []tools.Decision, live map[string]liveBot) {
	sem := make(chan struct{}, sendConcurrency)
	var wg sync.WaitGroup
	for _, d := range decisions {
		wg.Add(1)
		go func(d tools.Decision) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			result := s.sendOne(ctx, id, d, live[d.Bot])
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

func (s *Service) sendOne(ctx context.Context, id string, d tools.Decision, live liveBot) Result {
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
	subject, body := tools.DecisionMessage(d)
	req := orca.SendRequest{
		BotUUID: d.Bot, Subject: subject, Body: body, Item: d.Item,
		IdempotencyKey: fmt.Sprintf("%s/%s/%s/%d", retryKeyPrefix, id, d.Bot, d.Item),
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

func (s *Service) attempted(id string, d tools.Decision) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, key := range s.records[id].Attempted {
		if key == resultKey(d.Bot, d.Item) {
			return true
		}
	}
	return false
}

func (s *Service) markAttempted(id string, d tools.Decision) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	key := resultKey(d.Bot, d.Item)
	for _, existing := range r.Attempted {
		if existing == key {
			return nil
		}
	}
	r.Attempted = append(r.Attempted, key)
	if err := s.persistLocked(); err != nil {
		r.Attempted = r.Attempted[:len(r.Attempted)-1]
		return err
	}
	return nil
}

// sentByAnother reports whether another record already sent (or is sending)
// an answer to this question.
func (s *Service) sentByAnother(d tools.Decision, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.records {
		if r.ID == id {
			continue
		}
		for _, other := range r.decisions {
			if other.Key() == d.Key() {
				if status := questionStatus(r, other); status == OutcomeSent || status == OutcomeUnknown || status == "sending" {
					return true
				}
			}
		}
	}
	return false
}

func (s *Service) record(id string, result Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	r.Results = append(r.Results, result)
	r.UpdatedAt = s.opts.Now().UnixMilli()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("answer: state file not written: %v", err)
	}
}

func (s *Service) finish(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.records[id]
	r.Status = Completed
	r.UpdatedAt = s.opts.Now().UnixMilli()
	if err := s.persistLocked(); err != nil {
		s.opts.Log("answer: state file not written: %v", err)
	}
}

// pruneLocked drops finished records past the retention.
func (s *Service) pruneLocked() {
	now := s.opts.Now()
	for id, r := range s.records {
		if r.Status == Completed && now.Sub(time.UnixMilli(r.UpdatedAt)) > Retention {
			delete(s.records, id)
		}
	}
}

// persistLocked writes the whole state atomically (a temporary file renamed
// over the old one).
func (s *Service) persistLocked() error {
	file := stateFile{Records: make([]*Record, 0, len(s.records))}
	for _, r := range s.records {
		file.Records = append(file.Records, r)
	}
	sort.Slice(file.Records, func(i, j int) bool { return file.Records[i].CreatedAt < file.Records[j].CreatedAt })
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
