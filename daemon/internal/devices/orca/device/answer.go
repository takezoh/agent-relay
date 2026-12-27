package device

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/answers"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// sendKeyPattern is the relay retry key of one send: 16 random bytes in
// lower-case hex (the 32 lower-case hex characters the caller must pass).
var sendKeyPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// answer sends the owner's answers from Agent Briefing's screen to the bots.
// Only the configured BriefingCaller may call it; every other caller is
// refused before anything is read or kept. The first call claims its
// request_id, validates the live items, turns stale and held cards into
// per-card results, creates one record for the sendable rest under the
// service lock, and starts its executor. A first call that cannot read
// Orca answers not_sent: it held the claim and made no record, so nothing was
// sent under that request_id. A repeat with the same request_id returns the
// record's current status and results without re-validating or sending again.
func (d *Device) answer(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	if d.opts.BriefingCaller == "" || frame.Caller != d.opts.BriefingCaller {
		return contract.NewToolResultError(frame.CallID, "forbidden", "Only Agent Briefing's device may call answer.")
	}
	if !sendKeyPattern.MatchString(frame.RequestID) {
		return invalidArguments(frame.CallID, fmt.Errorf("%s: request_id must be 32 lower-case hex characters", tools.ToolAnswer))
	}
	request, err := tools.ParseAnswer(frame.Arguments)
	if err != nil {
		return invalidArguments(frame.CallID, err)
	}
	status, found, release, err := d.opts.Answers.Begin(frame.RequestID, request)
	switch {
	case found:
		return sendResult(frame.CallID, status, err)
	case errors.Is(err, answers.ErrInFlight):
		return contract.NewToolResultError(frame.CallID, "busy", err.Error())
	}
	defer release()

	live := map[string]tools.LiveBot{}
	var involved []orca.Bot
	for _, decision := range request {
		bot, ok := d.declaredBot(decision.Bot)
		if !ok {
			return invalidArguments(frame.CallID, fmt.Errorf("%s: unknown bot %q", tools.ToolAnswer, decision.Bot))
		}
		key := strings.ToLower(bot.ID)
		if _, seen := live[key]; !seen {
			live[key] = tools.LiveBot{ID: bot.ID, Name: bot.Name}
			involved = append(involved, bot)
		}
	}
	if err := d.readNeedsYou(ctx, involved, live); err != nil {
		return toolCallResult(frame.CallID, tools.Failure("not_sent", fmt.Sprintf("Nothing was sent: Orca could not be read (%v).", err)))
	}
	checked := make([]tools.Decision, 0, len(request))
	stale := make([]answers.Result, 0)
	for i, arg := range request {
		bot := live[strings.ToLower(arg.Bot)]
		decision, problem := tools.ValidateDecision(arg, bot, i)
		if problem == nil {
			checked = append(checked, decision)
			continue
		}
		if problem.Code == "invalid_arguments" {
			return invalidArguments(frame.CallID, problem)
		}
		stale = append(stale, answers.Result{
			Bot: strings.ToLower(bot.ID), Item: arg.Item, Outcome: answers.OutcomeStale, Error: problem.Message,
		})
	}
	status, err = d.opts.Answers.Submit(frame.Caller, frame.RequestID, checked, stale)
	if err != nil {
		return sendResult(frame.CallID, answers.SendStatus{}, err)
	}
	return sendResult(frame.CallID, status, nil)
}

func sendResult(callID string, status answers.SendStatus, err error) contract.ToolResult {
	if err != nil {
		if errors.Is(err, answers.ErrMismatch) {
			return invalidArguments(callID, err)
		}
		return toolCallResult(callID, tools.Failure("tool_failed", err.Error()))
	}
	text := fmt.Sprintf("%s: %s, %d result(s)", tools.ToolAnswer, status.Status, len(status.Results))
	return toolCallResult(callID, tools.Success(text, status))
}

// readNeedsYou reads each involved bot's Needs-you items, four bots at a time.
func (d *Device) readNeedsYou(ctx context.Context, bots []orca.Bot, live map[string]tools.LiveBot) error {
	var (
		mu       sync.Mutex
		firstErr error
		wg       sync.WaitGroup
	)
	sem := make(chan struct{}, 4)
	for _, bot := range bots {
		wg.Add(1)
		go func(bot orca.Bot) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			page, err := d.opts.Items.ItemList(ctx, bot, []string{"needs_you"}, tools.MaxLimit)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("reading the items of %s: %w", bot.Name, err)
				}
				return
			}
			entry := live[strings.ToLower(bot.ID)]
			entry.Items = make(map[int]orca.Item, len(page.Items))
			for _, item := range page.Items {
				entry.Items[item.Number] = item
			}
			live[strings.ToLower(bot.ID)] = entry
		}(bot)
	}
	wg.Wait()
	return firstErr
}
