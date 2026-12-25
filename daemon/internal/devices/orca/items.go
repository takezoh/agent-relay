package orca

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// cliValue is the shape a dispatch id or a server name read from Orca must have
// before it goes back to the Orca CLI as an argument: never a flag.
var cliValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Item is one Orca bot item as `orca bot item list/show --json` returns it.
// Unknown fields are ignored by the decoder.
type Item struct {
	Number      int           `json:"number"`
	Title       string        `json:"title"`
	Status      string        `json:"status"`
	Description string        `json:"description,omitempty"`
	DoneMeans   string        `json:"doneMeans,omitempty"`
	Assignee    *ItemActor    `json:"assignee,omitempty"`
	Owner       *ItemActor    `json:"owner,omitempty"`
	Wait        *ItemWait     `json:"wait,omitempty"`
	Question    *ItemQuestion `json:"question,omitempty"`
	Links       []ItemLink    `json:"links,omitempty"`
	Version     int           `json:"version"`
	LastEventID string        `json:"lastEventId,omitempty"`
	CreatedAt   *int64        `json:"createdAt,omitempty"`
	UpdatedAt   *int64        `json:"updatedAt,omitempty"`
	ClosedAt    *int64        `json:"closedAt,omitempty"`
	CloseNote   string        `json:"closeNote,omitempty"`
	// LastActivityAt is read only to bound a page: `bot item list` lists the
	// newest change first, and an item's close is never later than its changes.
	LastActivityAt *int64 `json:"lastActivityAt,omitempty"`
}

// ItemActor is a bot or other actor named on an item or an event.
type ItemActor struct {
	Kind   string `json:"kind,omitempty"`
	BotID  string `json:"botId,omitempty"`
	ChatID string `json:"chatId,omitempty"`
	Name   string `json:"name,omitempty"`
}

// ItemWait is what a Waiting item waits on and since when (milliseconds).
type ItemWait struct {
	Text string `json:"text"`
	At   *int64 `json:"at,omitempty"`
}

// ItemQuestion is the Needs-you question attached to an item.
type ItemQuestion struct {
	EventID   string         `json:"eventId"`
	Gist      string         `json:"gist"`
	Text      string         `json:"text"`
	Decisions []ItemDecision `json:"decisions"`
}

// ItemDecision is one ask of a question. Multi is nil unless Orca returned it.
type ItemDecision struct {
	Question string      `json:"question"`
	Multi    *bool       `json:"multi,omitempty"`
	Replies  []ItemReply `json:"replies"`
}

// ItemReply is one option of a decision. Detail is nil unless Orca returned it.
type ItemReply struct {
	Label       string  `json:"label"`
	Recommended bool    `json:"recommended"`
	Detail      *string `json:"detail,omitempty"`
}

// ItemLink is one link on an item: a dispatch (worker), a pull request, or an
// automation.
type ItemLink struct {
	Kind      string  `json:"kind"`
	Ref       string  `json:"ref,omitempty"`
	Latest    string  `json:"latest,omitempty"`
	Title     string  `json:"title,omitempty"`
	State     string  `json:"state,omitempty"`
	StartedAt *int64  `json:"startedAt,omitempty"`
	SettledAt *int64  `json:"settledAt,omitempty"`
	PR        *ItemPR `json:"pr,omitempty"`
}

// ItemPR is the pull request carried by a link.
type ItemPR struct {
	URL    string `json:"url"`
	State  string `json:"state,omitempty"`
	Number int    `json:"number,omitempty"`
}

// ItemPage is one `bot item list --json` answer.
type ItemPage struct {
	Items      []Item `json:"items"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// ItemDetail is one `bot item show --json` answer.
type ItemDetail struct {
	Item   Item        `json:"item"`
	Events []ItemEvent `json:"events"`
}

// ItemEvent is one event of an item, oldest first.
type ItemEvent struct {
	ID    string          `json:"id"`
	Kind  string          `json:"kind"`
	Actor ItemActor       `json:"actor"`
	Data  json.RawMessage `json:"data"`
	At    int64           `json:"at"`
}

// Worker is what one `orchestration worker-show --json --full` answer says
// about a worker, reduced to the fields the device reads. The full record is
// read because its concise view loses two facts: it prints a background task
// or a stalled model in place of the agent's state, and it reports
// waitingOnHuman "unknown" whenever Orca's wait probe did not run, which is
// every chat worker.
type Worker struct {
	DispatchID string
	State      string // worker.state: ready, completed, failed, …
	Stage      string // worker.stage
	Liveness   string // projection.liveness.verdict: live, exited, unverifiable
	// AgentState is the worker agent's status as Orca records it
	// (projection.stage.activity): working, blocked, waiting or done.
	AgentState string
	// Wait is observation.agentWait.
	Wait AgentWait
	// Server names the paired server a worker runs on when this record is only
	// Orca's summary of it (no projection): its state is read there.
	Server string
}

// AgentWait is Orca's wait probe (observation.agentWait). Orca's own notes:
// absent means it never looked, null means it looked and found no wait, a
// value names a prompt only a human can answer and how it knew.
type AgentWait struct {
	Looked  bool
	Waiting bool
	Reason  string
	Source  string // hook, prompt-text or title
}

// workerRecord is the part of the full worker-show record that Worker reads.
type workerRecord struct {
	Dispatch *struct {
		ID string `json:"id"`
	} `json:"dispatch"`
	Worker struct {
		DispatchID string `json:"dispatchId"`
		State      string `json:"state"`
		Stage      string `json:"stage"`
	} `json:"worker"`
	Projection *struct {
		Liveness struct {
			Verdict string `json:"verdict"`
		} `json:"liveness"`
		Stage struct {
			Activity string `json:"activity"`
		} `json:"stage"`
	} `json:"projection"`
	Observation *struct {
		AgentWait json.RawMessage `json:"agentWait"`
	} `json:"observation"`
	Server *struct {
		Name string `json:"name"`
	} `json:"server"`
}

// ParseWorker reads a full worker-show result.
func ParseWorker(raw json.RawMessage) (Worker, error) {
	var record workerRecord
	if err := json.Unmarshal(raw, &record); err != nil {
		return Worker{}, err
	}
	worker := Worker{DispatchID: record.Worker.DispatchID, State: record.Worker.State, Stage: record.Worker.Stage}
	if record.Dispatch != nil && record.Dispatch.ID != "" {
		worker.DispatchID = record.Dispatch.ID
	}
	if record.Projection != nil {
		worker.Liveness = record.Projection.Liveness.Verdict
		worker.AgentState = record.Projection.Stage.Activity
	} else if record.Server != nil {
		worker.Server = record.Server.Name
	}
	if record.Observation != nil && len(record.Observation.AgentWait) > 0 {
		worker.Wait.Looked = true
		var wait *struct {
			Reason string `json:"reason"`
			Source string `json:"source"`
		}
		if err := json.Unmarshal(record.Observation.AgentWait, &wait); err != nil {
			return Worker{}, fmt.Errorf("observation.agentWait: %w", err)
		}
		if wait != nil {
			worker.Wait.Waiting = true
			worker.Wait.Reason = wait.Reason
			worker.Wait.Source = wait.Source
		}
	}
	return worker, nil
}

// ItemList runs `orca bot item list --bot <name> [...] --limit <n> --json`.
func (c *OrcaCliAdapter) ItemList(ctx context.Context, bot Bot, statuses []string, limit int) (ItemPage, error) {
	args := []string{"bot", "item", "list", "--bot", bot.Name}
	args = append(args, c.environmentArgs(bot)...)
	if len(statuses) > 0 {
		cliStatuses := make([]string, len(statuses))
		for i, status := range statuses {
			cliStatuses[i] = strings.ReplaceAll(status, "_", "-")
		}
		args = append(args, "--status", strings.Join(cliStatuses, ","))
	}
	args = append(args, "--limit", strconv.Itoa(limit), "--json")
	raw, err := c.readResult(ctx, "bot item list", args)
	if err != nil {
		return ItemPage{}, err
	}
	var result struct {
		Items      []Item `json:"items"`
		NextCursor string `json:"nextCursor"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return ItemPage{}, fmt.Errorf("orca bot item list: %w", err)
	}
	return ItemPage{Items: result.Items, NextCursor: result.NextCursor}, nil
}

// ItemShow runs `orca bot item show <n> [--after <event>] --json`.
func (c *OrcaCliAdapter) ItemShow(ctx context.Context, bot Bot, number int, after string) (ItemDetail, error) {
	args := []string{"bot", "item", "show", strconv.Itoa(number)}
	if after != "" {
		args = append(args, "--after", after)
	}
	args = append(args, c.environmentArgs(bot)...)
	args = append(args, "--json")
	raw, err := c.readResult(ctx, "bot item show", args)
	if err != nil {
		return ItemDetail{}, err
	}
	var result struct {
		Item   Item        `json:"item"`
		Events []ItemEvent `json:"events"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return ItemDetail{}, fmt.Errorf("orca bot item show: %w", err)
	}
	return ItemDetail{Item: result.Item, Events: result.Events}, nil
}

// WorkerShow runs `orca orchestration worker-show --dispatch <id> --json --full`.
// A bot on this computer may run a worker on a paired server; this computer
// then keeps only a summary of it, and the worker is read again on that server.
// That holds for an executor too (DirectOnly): DirectOnly is about the bots it
// holds, and the worker is not held by its Orca, so the only way to it from
// there is that Orca's pairing (`--environment <server>`).
func (c *OrcaCliAdapter) WorkerShow(ctx context.Context, bot Bot, dispatch string) (Worker, error) {
	if !cliValue.MatchString(dispatch) {
		return Worker{}, fmt.Errorf("orca orchestration worker-show: dispatch %q is not a dispatch id", dispatch)
	}
	worker, err := c.workerShow(ctx, dispatch, c.environmentArgs(bot))
	if err != nil || worker.Server == "" || !cliValue.MatchString(worker.Server) || strings.TrimSpace(bot.Host) != "" {
		return worker, err
	}
	there, err := c.workerShow(ctx, dispatch, []string{"--environment", worker.Server})
	if err != nil {
		return worker, nil
	}
	return there, nil
}

func (c *OrcaCliAdapter) workerShow(ctx context.Context, dispatch string, environment []string) (Worker, error) {
	args := []string{"orchestration", "worker-show", "--dispatch", dispatch}
	args = append(args, environment...)
	args = append(args, "--json", "--full")
	raw, err := c.readResult(ctx, "orchestration worker-show", args)
	if err != nil {
		return Worker{}, err
	}
	worker, err := ParseWorker(raw)
	if err != nil {
		return Worker{}, fmt.Errorf("orca orchestration worker-show: %w", err)
	}
	return worker, nil
}

// environmentArgs adds `--environment <host>` for a bot on a paired server,
// unless this adapter only talks to the executor that holds the bot directly.
func (c *OrcaCliAdapter) environmentArgs(bot Bot) []string {
	if c.DirectOnly {
		return nil
	}
	if host := strings.TrimSpace(bot.Host); host != "" {
		return []string{"--environment", host}
	}
	return nil
}

// readResult runs one read command and returns its ok:true result. A non-zero
// exit and an ok:false answer are both a *CLIError.
func (c *OrcaCliAdapter) readResult(ctx context.Context, command string, args []string) (json.RawMessage, error) {
	res, err := c.run(ctx, c.timeout(), args, nil)
	if err != nil {
		return nil, err
	}
	if res.ExitCode != 0 {
		return nil, failureOf(command, res.ExitCode, res.Stdout, res.Stderr)
	}
	envelope, err := ParseEnvelope(res.Stdout)
	if err != nil {
		return nil, fmt.Errorf("orca %s: %w", command, err)
	}
	if !envelope.OK {
		return nil, failureOf(command, res.ExitCode, res.Stdout, res.Stderr)
	}
	return envelope.Result, nil
}
