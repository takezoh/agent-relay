package device

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/contract"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
	"github.com/takezoh/agent-relay/daemon/internal/devices/orca/tools"
)

// ItemsPort is the read-only Orca surface the device tools use. Both the
// adapter and the fleet implement it.
type ItemsPort interface {
	ItemList(ctx context.Context, bot orca.Bot, statuses []string, limit int) (orca.ItemPage, error)
	ItemShow(ctx context.Context, bot orca.Bot, number int, after string) (orca.ItemDetail, error)
	WorkerShow(ctx context.Context, bot orca.Bot, dispatch string) (orca.Worker, error)
}

// ToolCall implements host.Device. Without an Items port the device declares no
// tools and answers every tool_call unknown_tool.
func (d *Device) ToolCall(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	if d.opts.Items == nil {
		return unknownTool(frame)
	}
	switch frame.Tool {
	case tools.ToolListItems:
		return d.listItems(ctx, frame)
	case tools.ToolGetItem:
		return d.getItem(ctx, frame)
	case tools.ToolGetWorker:
		return d.getWorker(ctx, frame)
	case tools.ToolDecide:
		if d.opts.Decisions == nil {
			return unknownTool(frame)
		}
		return d.decide(ctx, frame)
	default:
		return unknownTool(frame)
	}
}

func unknownTool(frame contract.Inbound) contract.ToolResult {
	return contract.NewToolResultError(frame.CallID, "unknown_tool",
		fmt.Sprintf("This device declares no tool named %s.", frame.Tool))
}

func invalidArguments(callID string, err error) contract.ToolResult {
	return contract.NewToolResultError(callID, "invalid_arguments", err.Error())
}

func toolCallResult(callID string, result tools.CallToolResult) contract.ToolResult {
	raw, err := json.Marshal(result)
	if err != nil {
		return contract.NewToolResultError(callID, "tool_failed", err.Error())
	}
	return contract.ToolResult{Type: contract.TypeToolResult, CallID: callID, OK: true, Result: raw}
}

// rememberDeclared stores the bots the last declare call returned, joined to
// the snapshot's orca.Bot by lower-cased id.
func (d *Device) rememberDeclared(ctx context.Context, snapBots []orca.Bot) []contract.Agent {
	declared := d.declare(ctx, snapBots)
	byID := make(map[string]orca.Bot, len(snapBots))
	for _, bot := range snapBots {
		byID[strings.ToLower(bot.ID)] = bot
	}
	remembered := make([]orca.Bot, 0, len(declared))
	seen := map[string]bool{}
	for _, agent := range declared {
		key := strings.ToLower(agent.AgentID)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if bot, ok := byID[key]; ok {
			remembered = append(remembered, bot)
			continue
		}
		remembered = append(remembered, orca.Bot{
			ID:        agent.AgentID,
			Name:      agent.Name,
			Specialty: agent.Description,
			Paused:    agent.Paused,
		})
	}
	d.botsMu.Lock()
	d.bots = remembered
	d.botsMu.Unlock()
	return declared
}

func (d *Device) declaredBot(id string) (orca.Bot, bool) {
	key := strings.ToLower(id)
	if key == "" {
		return orca.Bot{}, false
	}
	d.botsMu.RLock()
	defer d.botsMu.RUnlock()
	for _, bot := range d.bots {
		if strings.ToLower(bot.ID) == key {
			return bot, true
		}
	}
	return orca.Bot{}, false
}

func (d *Device) declaredBots() []orca.Bot {
	d.botsMu.RLock()
	defer d.botsMu.RUnlock()
	return append([]orca.Bot(nil), d.bots...)
}

func (d *Device) listItems(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	args, err := tools.ParseListItems(frame.Arguments)
	if err != nil {
		return invalidArguments(frame.CallID, err)
	}
	var bots []orca.Bot
	if len(args.Bots) == 0 {
		bots = d.declaredBots()
	} else {
		bots = make([]orca.Bot, 0, len(args.Bots))
		for _, id := range args.Bots {
			bot, ok := d.declaredBot(id)
			if !ok {
				return invalidArguments(frame.CallID, fmt.Errorf("%s: unknown bot %q", tools.ToolListItems, id))
			}
			bots = append(bots, bot)
		}
	}
	results := d.listItemsForBots(ctx, bots, args)
	if args.WorkerWaits {
		d.readWorkerWaits(ctx, bots, results)
	}
	readAt := tools.FormatTime(time.Now())
	return toolCallResult(frame.CallID, tools.BuildListItemsResult(readAt, results))
}

// workerWaitMargin is the time before the call's deadline after which no
// worker read starts, so the answer still leaves in time.
const workerWaitMargin = 3 * time.Second

// readWorkerWaits sets waiting_on_human on every running worker of the read
// bots: one worker-show per dispatch, four at a time, started only while the
// call has time left. A worker that was not read, or whose read failed, is
// unknown.
func (d *Device) readWorkerWaits(ctx context.Context, bots []orca.Bot, results []tools.ListBot) {
	type key struct {
		bot      int
		dispatch string
	}
	waits := map[key]string{}
	var order []key
	for i, result := range results {
		for _, item := range result.Items {
			for _, worker := range item.Workers {
				k := key{i, worker.Dispatch}
				if worker.State != "working" || worker.Dispatch == "" {
					continue
				}
				// A dispatch id get_worker would refuse is not read: it stays unknown.
				if !tools.ValidDispatch(worker.Dispatch) {
					waits[k] = tools.WaitingUnknown
					continue
				}
				if _, ok := waits[k]; !ok {
					waits[k] = tools.WaitingUnknown
					order = append(order, k)
				}
			}
		}
	}
	// The reads end workerWaitMargin before the call's own deadline, so the
	// answer still leaves in time; a read cut there leaves its worker unknown.
	readCtx := ctx
	if deadline, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		readCtx, cancel = context.WithDeadline(ctx, deadline.Add(-workerWaitMargin))
		defer cancel()
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, k := range order {
		select {
		case sem <- struct{}{}:
		case <-readCtx.Done():
		}
		if readCtx.Err() != nil {
			break
		}
		wg.Add(1)
		go func(k key) {
			defer wg.Done()
			defer func() { <-sem }()
			worker, err := d.opts.Items.WorkerShow(readCtx, bots[k.bot], k.dispatch)
			if err != nil {
				return
			}
			mu.Lock()
			waits[k] = tools.WaitingOnHuman(worker)
			mu.Unlock()
		}(k)
	}
	wg.Wait()
	for i := range results {
		for j := range results[i].Items {
			for w := range results[i].Items[j].Workers {
				worker := &results[i].Items[j].Workers[w]
				if wait, ok := waits[key{i, worker.Dispatch}]; ok && worker.State == "working" {
					worker.WaitingOnHuman = wait
				}
			}
		}
	}
}

func (d *Device) listItemsForBots(ctx context.Context, bots []orca.Bot, args tools.ListItemsArgs) []tools.ListBot {
	results := make([]tools.ListBot, len(bots))
	if len(bots) == 0 {
		return results
	}
	// At most four bots are read at a time.
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i := range bots {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				results[i] = failedBot(bots[i], ctx.Err())
				return
			}
			results[i] = d.readListBot(ctx, bots[i], args)
		}(i)
	}
	wg.Wait()
	return results
}

func (d *Device) readListBot(ctx context.Context, bot orca.Bot, args tools.ListItemsArgs) tools.ListBot {
	page, err := d.opts.Items.ItemList(ctx, bot, args.Statuses, args.Limit)
	if err != nil {
		return failedBot(bot, err)
	}
	items := append([]orca.Item(nil), page.Items...)
	truncated := page.NextCursor != ""
	if args.ClosedSince != nil {
		closedPage, err := d.opts.Items.ItemList(ctx, bot, []string{"done", "canceled"}, args.Limit)
		if err != nil {
			return failedBot(bot, err)
		}
		kept := make([]orca.Item, 0, len(closedPage.Items))
		for _, item := range closedPage.Items {
			if item.ClosedAt == nil {
				continue
			}
			if !time.UnixMilli(*item.ClosedAt).Before(*args.ClosedSince) {
				kept = append(kept, item)
			}
		}
		// Orca lists newest change first, and an item is never closed after
		// its last change, so every item past this page closed no later than
		// the last item's latest time. Only when that time is before
		// closed_since can nothing on the next page be wanted.
		if closedPage.NextCursor != "" && len(closedPage.Items) > 0 {
			latest, known := latestTime(closedPage.Items[len(closedPage.Items)-1])
			if !known || !time.UnixMilli(latest).Before(*args.ClosedSince) {
				truncated = true
			}
		}
		items = append(items, kept...)
	}
	views := make([]tools.ItemView, 0, len(items))
	for _, item := range items {
		view := tools.ProjectItem(item)
		if d.opts.Decisions != nil && view.Question != nil && item.Status == "needs_you" {
			view.Question.Decision = d.opts.Decisions.QuestionDecision(bot.ID, item.Number, item.Question.EventID)
		}
		views = append(views, view)
	}
	return tools.ListBot{Bot: bot.ID, Name: bot.Name, OK: true, Truncated: truncated, Items: views}
}

// latestTime is the latest of an item's change, activity and close times
// (milliseconds), and false when Orca gave none of them.
func latestTime(item orca.Item) (int64, bool) {
	var latest int64
	known := false
	for _, t := range []*int64{item.UpdatedAt, item.LastActivityAt, item.ClosedAt} {
		if t != nil && (!known || *t > latest) {
			latest, known = *t, true
		}
	}
	return latest, known
}

func failedBot(bot orca.Bot, err error) tools.ListBot {
	return tools.ListBot{
		Bot:       bot.ID,
		Name:      bot.Name,
		OK:        false,
		Error:     &tools.ToolError{Code: failureCode(err), Message: err.Error()},
		Truncated: false,
		Items:     []tools.ItemView{},
	}
}

func (d *Device) getItem(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	args, err := tools.ParseGetItem(frame.Arguments)
	if err != nil {
		return invalidArguments(frame.CallID, err)
	}
	bot, ok := d.declaredBot(args.Bot)
	if !ok {
		return invalidArguments(frame.CallID, fmt.Errorf("%s: unknown bot %q", tools.ToolGetItem, args.Bot))
	}
	detail, err := d.opts.Items.ItemShow(ctx, bot, args.Item, args.AfterEvent)
	if err != nil {
		return toolCallResult(frame.CallID, tools.Failure(failureCode(err), err.Error()))
	}
	if detail.Item.Owner == nil || !strings.EqualFold(detail.Item.Owner.BotID, bot.ID) {
		message := fmt.Sprintf("Item %d is not owned by bot %s.", args.Item, bot.ID)
		return toolCallResult(frame.CallID, tools.Failure("not_found", message))
	}
	result := tools.ProjectItemDetail(bot.ID, detail.Item, detail.Events)
	text := fmt.Sprintf("get_item: %s item %d (%s)", bot.Name, detail.Item.Number, detail.Item.Status)
	return toolCallResult(frame.CallID, tools.BuildGetItemResult(text, result))
}

func (d *Device) getWorker(ctx context.Context, frame contract.Inbound) contract.ToolResult {
	args, err := tools.ParseGetWorker(frame.Arguments)
	if err != nil {
		return invalidArguments(frame.CallID, err)
	}
	bot, ok := d.declaredBot(args.Bot)
	if !ok {
		return invalidArguments(frame.CallID, fmt.Errorf("%s: unknown bot %q", tools.ToolGetWorker, args.Bot))
	}
	worker, err := d.opts.Items.WorkerShow(ctx, bot, args.Dispatch)
	if err != nil {
		return toolCallResult(frame.CallID, tools.Failure(failureCode(err), err.Error()))
	}
	result := tools.ProjectWorker(bot.ID, args.Dispatch, worker)
	text := fmt.Sprintf("get_worker: %s %s", args.Dispatch, worker.State)
	if worker.State == "" {
		text = "get_worker: " + args.Dispatch
	}
	return toolCallResult(frame.CallID, tools.Success(text, result))
}

func failureCode(err error) string {
	if errors.Is(err, orca.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
		return "orca_timeout"
	}
	return "orca_failed"
}
