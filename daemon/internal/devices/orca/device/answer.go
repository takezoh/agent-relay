package device

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/decisions"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// sendKeyPattern is the relay retry key of one direct send: 16 random bytes in
// lower-case hex (the 32 lower-case hex characters the caller must pass).
var sendKeyPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// answer sends the owner's answers from Agent Briefing's screen directly to
// the bots. Only the configured BriefingCaller may call it; every other caller
// is refused before anything is read or kept. The first call claims its
// request_id, validates the live items, turns stale and held cards into
// per-card results, creates one direct record for the sendable rest under the
// service lock, and starts the shared executor. A first call that cannot read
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
	status, found, release, err := d.opts.Decisions.StartDirect(frame.RequestID, request)
	switch {
	case found:
		return directResult(frame.CallID, status, err)
	case errors.Is(err, decisions.ErrInFlight):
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
	stale := make([]decisions.Result, 0)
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
		stale = append(stale, decisions.Result{
			Bot: strings.ToLower(bot.ID), Item: arg.Item, Outcome: decisions.OutcomeStale, Error: problem.Message,
		})
	}
	status, err = d.opts.Decisions.SubmitDirect(frame.Caller, frame.RequestID, checked, stale)
	if err != nil {
		return directResult(frame.CallID, decisions.DirectStatus{}, err)
	}
	return directResult(frame.CallID, status, nil)
}

func directResult(callID string, status decisions.DirectStatus, err error) contract.ToolResult {
	if err != nil {
		if errors.Is(err, decisions.ErrDirectMismatch) {
			return invalidArguments(callID, err)
		}
		var tooLarge *decisions.TooLargeError
		if errors.As(err, &tooLarge) {
			return toolCallResult(callID, tools.Failure("too_large", err.Error()))
		}
		return toolCallResult(callID, tools.Failure("tool_failed", err.Error()))
	}
	text := fmt.Sprintf("%s: %s, %d result(s)", tools.ToolAnswer, status.Status, len(status.Results))
	return toolCallResult(callID, tools.Success(text, status))
}
