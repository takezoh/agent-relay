package device

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/decisions"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// submitted is decide's answer to a first call.
type submitted struct {
	ApprovalID  string           `json:"approval_id"`
	ApprovalURL string           `json:"approval_url"`
	ExpiresAt   string           `json:"expires_at"`
	Decisions   []tools.Decision `json:"decisions"`
}

// decide freezes decisions in Agent Auth (first call) or reports an approval
// (approval_id). Nothing is sent during a call: the approval's executor sends
// once the owner approves.
func (d *Device) decide(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	args, err := tools.ParseDecide(frame.Arguments)
	if err != nil {
		return invalidArguments(frame.CallID, err)
	}
	if args.ApprovalID != "" {
		view, ok := d.opts.Decisions.Status(args.ApprovalID)
		if !ok {
			return toolCallResult(frame.CallID, tools.Failure("not_found", fmt.Sprintf("This device has no approval %s.", args.ApprovalID)))
		}
		return toolCallResult(frame.CallID, tools.Success(fmt.Sprintf("decide: approval %s is %s", view.ApprovalID, view.Status), view))
	}

	// A retried first call (the relay's request_id) returns the same approval
	// even if the items changed since.
	if sub, ok, err := d.opts.Decisions.Repeat(frame.Caller, frame.RequestID); ok {
		if err != nil {
			return contract.NewToolResultError(frame.CallID, "busy", err.Error())
		}
		return submittedResult(frame.CallID, sub)
	}

	live := map[string]tools.LiveBot{}
	var involved []orca.Bot
	for _, decision := range args.Decisions {
		bot, ok := d.declaredBot(decision.Bot)
		if !ok {
			return invalidArguments(frame.CallID, fmt.Errorf("%s: unknown bot %q", tools.ToolDecide, decision.Bot))
		}
		key := strings.ToLower(bot.ID)
		if _, seen := live[key]; !seen {
			live[key] = tools.LiveBot{ID: bot.ID, Name: bot.Name}
			involved = append(involved, bot)
		}
	}
	if err := d.readNeedsYou(ctx, involved, live); err != nil {
		return toolCallResult(frame.CallID, tools.Failure(failureCode(err), err.Error()))
	}
	checked, problem := tools.ValidateDecisions(args.Decisions, live)
	if problem != nil {
		if problem.Code == "invalid_arguments" {
			return invalidArguments(frame.CallID, problem)
		}
		return toolCallResult(frame.CallID, tools.Failure(problem.Code, problem.Message))
	}
	input, err := tools.CanonicalInput(tools.DecideInput{Caller: frame.Caller, Decisions: checked})
	if err != nil {
		return toolCallResult(frame.CallID, tools.Failure("too_large", err.Error()))
	}
	sub, err := d.opts.Decisions.Submit(ctx, frame.Caller, frame.RequestID, checked, input)
	var already *decisions.AlreadyDecided
	switch {
	case errors.As(err, &already):
		return toolCallResult(frame.CallID, tools.CallToolResult{
			IsError: true,
			Content: []tools.Content{{Type: "text", Text: already.Error()}},
			StructuredContent: tools.ErrorStructuredContent{Error: tools.ToolError{
				Code: "already_decided", Message: already.Error(), ApprovalID: already.ApprovalID,
			}},
		})
	case errors.Is(err, decisions.ErrInFlight):
		return contract.NewToolResultError(frame.CallID, "busy", err.Error())
	case err != nil:
		return toolCallResult(frame.CallID, tools.Failure("approval_failed", err.Error()))
	}
	return submittedResult(frame.CallID, sub)
}

func submittedResult(callID string, sub decisions.Submission) contract.ToolResult {
	result := submitted{
		ApprovalID:  sub.ApprovalID,
		ApprovalURL: sub.ApprovalURL,
		ExpiresAt:   tools.FormatTime(time.UnixMilli(sub.ExpiresAt)),
		Decisions:   sub.Decisions,
	}
	text := fmt.Sprintf("decide: %d decision(s) wait for the owner's approval at %s until %s", len(sub.Decisions), sub.ApprovalURL, result.ExpiresAt)
	return toolCallResult(callID, tools.Success(text, result))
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
