package tools

import (
	"time"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

const millisLayout = "2006-01-02T15:04:05.000Z"

// AssigneeView is the item's assignee in the list shape.
type AssigneeView struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// WaitView is what a Waiting item waits on and since when.
type WaitView struct {
	Text string  `json:"text"`
	At   *string `json:"at"`
}

// QuestionView is the Needs-you question attached to an item.
type QuestionView struct {
	EventID   string         `json:"event_id"`
	Gist      string         `json:"gist"`
	Text      string         `json:"text"`
	Decisions []DecisionView `json:"decisions"`
}

// DecisionView is one ask of a question. Multi is present only when Orca gave it.
type DecisionView struct {
	Question string      `json:"question"`
	Multi    *bool       `json:"multi,omitempty"`
	Replies  []ReplyView `json:"replies"`
}

// ReplyView is one option of a decision. Detail is present only when Orca gave it.
type ReplyView struct {
	Label       string  `json:"label"`
	Recommended bool    `json:"recommended"`
	Detail      *string `json:"detail,omitempty"`
}

// WorkerView is one dispatch link of an item.
type WorkerView struct {
	Dispatch  string  `json:"dispatch"`
	Title     string  `json:"title"`
	State     string  `json:"state"`
	StartedAt *string `json:"started_at"`
	SettledAt *string `json:"settled_at"`
	// WaitingOnHuman is set for a running worker when list_items is asked for
	// worker_waits: yes, no or unknown (WaitingOnHuman).
	WaitingOnHuman string `json:"waiting_on_human,omitempty"`
}

// ItemView is one item in the list shape.
type ItemView struct {
	Number      int           `json:"number"`
	Title       string        `json:"title"`
	Status      string        `json:"status"`
	Assignee    *AssigneeView `json:"assignee"`
	DoneMeans   string        `json:"done_means"`
	Wait        *WaitView     `json:"wait"`
	Question    *QuestionView `json:"question"`
	Workers     []WorkerView  `json:"workers"`
	PRs         []string      `json:"prs"`
	CreatedAt   *string       `json:"created_at"`
	UpdatedAt   *string       `json:"updated_at"`
	ClosedAt    *string       `json:"closed_at"`
	CloseNote   string        `json:"close_note,omitempty"`
	Version     int           `json:"version"`
	LastEventID string        `json:"last_event_id"`
}

// Whether a worker waits on a person, as WaitingOnHuman answers it.
const (
	WaitingYes     = "yes"
	WaitingNo      = "no"
	WaitingUnknown = "unknown"
)

// WaitingOnHuman applies Orca's own rule for a worker that needs a person.
// Orca's bot sidebar marks an agent as needing you when its state is blocked
// or waiting ("blocked and waiting both mean the agent needs a person; which
// one appears depends on the agent", `orca agent list`); a Claude chat worker
// at a permission prompt reads blocked. Orca's wait probe (agentWait), where
// it ran, names such a prompt directly. A live agent that is working or done
// (idle at its prompt, waiting for mail) does not wait on a person, and an
// exited worker waits on nothing. Anything else is unknown, never no.
func WaitingOnHuman(worker orca.Worker) string {
	if worker.Wait.Waiting {
		return WaitingYes
	}
	switch worker.Liveness {
	case "exited":
		return WaitingNo
	case "live":
		switch worker.AgentState {
		case "blocked", "waiting":
			return WaitingYes
		case "working", "done":
			return WaitingNo
		}
	}
	return WaitingUnknown
}

// ProjectItem turns an Orca item into the tool's list shape.
func ProjectItem(item orca.Item) ItemView {
	view := ItemView{
		Number:      item.Number,
		Title:       item.Title,
		Status:      item.Status,
		DoneMeans:   item.DoneMeans,
		Workers:     make([]WorkerView, 0),
		PRs:         make([]string, 0),
		CreatedAt:   formatMillis(item.CreatedAt),
		UpdatedAt:   formatMillis(item.UpdatedAt),
		ClosedAt:    formatMillis(item.ClosedAt),
		CloseNote:   item.CloseNote,
		Version:     item.Version,
		LastEventID: item.LastEventID,
	}
	if item.Assignee != nil {
		view.Assignee = &AssigneeView{Kind: item.Assignee.Kind, Name: item.Assignee.Name}
	}
	if item.Wait != nil {
		view.Wait = &WaitView{Text: item.Wait.Text, At: formatMillis(item.Wait.At)}
	}
	if item.Question != nil {
		question := &QuestionView{
			EventID:   item.Question.EventID,
			Gist:      item.Question.Gist,
			Text:      item.Question.Text,
			Decisions: make([]DecisionView, 0, len(item.Question.Decisions)),
		}
		for _, decision := range item.Question.Decisions {
			dv := DecisionView{
				Question: decision.Question,
				Multi:    decision.Multi,
				Replies:  make([]ReplyView, 0, len(decision.Replies)),
			}
			for _, reply := range decision.Replies {
				dv.Replies = append(dv.Replies, ReplyView{
					Label:       reply.Label,
					Recommended: reply.Recommended,
					Detail:      reply.Detail,
				})
			}
			question.Decisions = append(question.Decisions, dv)
		}
		view.Question = question
	}
	seenPR := map[string]bool{}
	addPR := func(url string) {
		if url == "" || seenPR[url] {
			return
		}
		seenPR[url] = true
		view.PRs = append(view.PRs, url)
	}
	for _, link := range item.Links {
		switch link.Kind {
		case "dispatch":
			dispatch := link.Latest
			if dispatch == "" {
				dispatch = link.Ref
			}
			view.Workers = append(view.Workers, WorkerView{
				Dispatch:  dispatch,
				Title:     link.Title,
				State:     link.State,
				StartedAt: formatMillis(link.StartedAt),
				SettledAt: formatMillis(link.SettledAt),
			})
			if link.PR != nil {
				addPR(link.PR.URL)
			}
		case "pr":
			if link.PR != nil {
				addPR(link.PR.URL)
			}
		}
	}
	return view
}

func formatMillis(ms *int64) *string {
	if ms == nil || *ms <= 0 {
		return nil
	}
	return formatMillisValue(*ms)
}

// FormatTime renders a time in the millisecond layout every result uses.
func FormatTime(t time.Time) string {
	return t.UTC().Format(millisLayout)
}

func formatMillisValue(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	text := FormatTime(time.UnixMilli(ms))
	return &text
}
