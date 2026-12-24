package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf16"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// ToolDecide passes the owner's answers to Needs-you questions to the bots,
// once the owner approves them in Agent Auth.
const ToolDecide = "decide"

// DecideOperation is the tool name frozen in Agent Auth.
const DecideOperation = "orca.decide"

// Limits of one decide call (design §4.2).
const (
	MaxDecisions = 20
	// MaxApprovalInput is Agent Auth's limit on a frozen input, in UTF-16
	// code units.
	MaxApprovalInput = 8192
)

// DecideArgs is one decide call: either new decisions, or the id of an
// approval to report on. Exactly one is set.
type DecideArgs struct {
	Decisions  []DecisionArg
	ApprovalID string
}

// DecisionArg is the caller's answer to one item's question.
type DecisionArg struct {
	Bot           string
	Item          int
	QuestionEvent string
	Answers       []AnswerArg
}

// AnswerArg answers one ask of the question: Ask is its index in
// question.decisions, Choices are reply labels.
type AnswerArg struct {
	Ask     int
	Choices []string
}

// Decision is a decision checked against the live item. It is what Agent Auth
// freezes and what the executor sends; bot names, titles and question texts are
// there so the owner reads what they approve.
type Decision struct {
	Bot           string   `json:"bot"`
	BotName       string   `json:"bot_name"`
	Item          int      `json:"item"`
	Title         string   `json:"title"`
	QuestionEvent string   `json:"question_event"`
	Answers       []Answer `json:"answers"`
}

// Answer is one ask with the chosen labels.
type Answer struct {
	Ask      int      `json:"ask"`
	Question string   `json:"question"`
	Choices  []string `json:"choices"`
}

// DecideInput is the canonical input frozen in Agent Auth: the verified caller
// and the decisions. Its JSON is deterministic (struct field order).
type DecideInput struct {
	Caller    string     `json:"caller"`
	Decisions []Decision `json:"decisions"`
}

// Key names one question of one item of one bot.
func (d Decision) Key() string { return QuestionKey(d.Bot, d.Item, d.QuestionEvent) }

// QuestionKey is the record key of a question: bot id, item number, event id.
func QuestionKey(bot string, item int, event string) string {
	return fmt.Sprintf("%s/%d/%s", strings.ToLower(strings.TrimSpace(bot)), item, event)
}

// ParseDecide validates decide arguments. It checks shape only; the live
// items are checked by ValidateDecisions.
func ParseDecide(raw json.RawMessage) (DecideArgs, error) {
	props, err := objectProps(raw, ToolDecide, "decisions", "approval_id")
	if err != nil {
		return DecideArgs{}, err
	}
	rawDecisions, hasDecisions := props["decisions"]
	rawID, hasID := props["approval_id"]
	if hasDecisions == hasID {
		return DecideArgs{}, fmt.Errorf("%s: give either decisions or approval_id", ToolDecide)
	}
	if hasID {
		id, err := rawString(rawID, ToolDecide, "approval_id")
		if err != nil {
			return DecideArgs{}, err
		}
		if !approvalIDPattern(id) {
			return DecideArgs{}, fmt.Errorf("%s: approval_id is not an approval id", ToolDecide)
		}
		return DecideArgs{ApprovalID: id}, nil
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(rawDecisions, &entries); err != nil || len(entries) < 1 || len(entries) > MaxDecisions {
		return DecideArgs{}, fmt.Errorf("%s: decisions must be an array of 1 to %d objects", ToolDecide, MaxDecisions)
	}
	args := DecideArgs{Decisions: make([]DecisionArg, 0, len(entries))}
	seen := map[string]bool{}
	for i, entry := range entries {
		where := fmt.Sprintf("decisions[%d]", i)
		decision, err := parseDecision(entry, where)
		if err != nil {
			return DecideArgs{}, err
		}
		key := fmt.Sprintf("%s/%d", strings.ToLower(decision.Bot), decision.Item)
		if seen[key] {
			return DecideArgs{}, fmt.Errorf("%s: %s repeats item %d of bot %s", ToolDecide, where, decision.Item, decision.Bot)
		}
		seen[key] = true
		args.Decisions = append(args.Decisions, decision)
	}
	return args, nil
}

func parseDecision(raw json.RawMessage, where string) (DecisionArg, error) {
	props, err := objectProps(raw, ToolDecide+": "+where, "bot", "item", "question_event", "answers")
	if err != nil {
		return DecisionArg{}, err
	}
	for _, name := range []string{"bot", "item", "question_event", "answers"} {
		if _, ok := props[name]; !ok {
			return DecisionArg{}, fmt.Errorf("%s: %s.%s is required", ToolDecide, where, name)
		}
	}
	var decision DecisionArg
	if decision.Bot, err = rawString(props["bot"], ToolDecide, where+".bot"); err != nil {
		return DecisionArg{}, err
	}
	if strings.TrimSpace(decision.Bot) == "" {
		return DecisionArg{}, fmt.Errorf("%s: %s.bot must be a non-empty string", ToolDecide, where)
	}
	if decision.Item, err = rawInt(props["item"], ToolDecide, where+".item"); err != nil {
		return DecisionArg{}, err
	}
	if decision.Item < 1 {
		return DecisionArg{}, fmt.Errorf("%s: %s.item must be at least 1", ToolDecide, where)
	}
	if decision.QuestionEvent, err = rawString(props["question_event"], ToolDecide, where+".question_event"); err != nil {
		return DecisionArg{}, err
	}
	if !safeID.MatchString(decision.QuestionEvent) {
		return DecisionArg{}, fmt.Errorf("%s: %s.question_event is not an event id", ToolDecide, where)
	}
	var answers []json.RawMessage
	if err := json.Unmarshal(props["answers"], &answers); err != nil || len(answers) < 1 {
		return DecisionArg{}, fmt.Errorf("%s: %s.answers must be a non-empty array", ToolDecide, where)
	}
	seenAsk := map[int]bool{}
	for j, rawAnswer := range answers {
		at := fmt.Sprintf("%s.answers[%d]", where, j)
		answerProps, err := objectProps(rawAnswer, ToolDecide+": "+at, "ask", "choices")
		if err != nil {
			return DecisionArg{}, err
		}
		if _, ok := answerProps["ask"]; !ok {
			return DecisionArg{}, fmt.Errorf("%s: %s.ask is required", ToolDecide, at)
		}
		if _, ok := answerProps["choices"]; !ok {
			return DecisionArg{}, fmt.Errorf("%s: %s.choices is required", ToolDecide, at)
		}
		var answer AnswerArg
		if answer.Ask, err = rawInt(answerProps["ask"], ToolDecide, at+".ask"); err != nil {
			return DecisionArg{}, err
		}
		if answer.Ask < 0 {
			return DecisionArg{}, fmt.Errorf("%s: %s.ask must be at least 0", ToolDecide, at)
		}
		if seenAsk[answer.Ask] {
			return DecisionArg{}, fmt.Errorf("%s: %s answers ask %d twice", ToolDecide, where, answer.Ask)
		}
		seenAsk[answer.Ask] = true
		if answer.Choices, err = rawStrings(answerProps["choices"], ToolDecide, at+".choices"); err != nil {
			return DecisionArg{}, err
		}
		if len(answer.Choices) < 1 {
			return DecisionArg{}, fmt.Errorf("%s: %s.choices must not be empty", ToolDecide, at)
		}
		decision.Answers = append(decision.Answers, answer)
	}
	return decision, nil
}

// approvalIDPattern is Agent Auth's request id: 13-digit Unix ms, '-', 32 hex.
func approvalIDPattern(id string) bool {
	if len(id) != 46 || id[13] != '-' {
		return false
	}
	for i, r := range id {
		switch {
		case i == 13:
		case i < 13 && r >= '0' && r <= '9':
		case i > 13 && ((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')):
		default:
			return false
		}
	}
	return true
}

// DecisionProblem is a decision the live item refuses. Code is
// invalid_arguments when the caller named an ask or a choice the question does
// not have, and stale when the item no longer asks that question.
type DecisionProblem struct {
	Code    string
	Message string
}

func (p *DecisionProblem) Error() string { return p.Message }

// LiveBot is one bot's Needs-you items as Orca lists them now.
type LiveBot struct {
	ID    string
	Name  string
	Items map[int]orca.Item
}

// ValidateDecisions checks each decision against its bot's live Needs-you
// items: the item asks the question named by question_event, every ask of it is
// answered once, each choice is one of that ask's labels, and more than one
// choice only where the ask allows several. bots is keyed by lower-case id.
func ValidateDecisions(args []DecisionArg, bots map[string]LiveBot) ([]Decision, *DecisionProblem) {
	out := make([]Decision, 0, len(args))
	for i, arg := range args {
		where := fmt.Sprintf("decisions[%d]", i)
		bot, ok := bots[strings.ToLower(arg.Bot)]
		if !ok {
			return nil, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %s: unknown bot %q", ToolDecide, where, arg.Bot)}
		}
		item, ok := bot.Items[arg.Item]
		if !ok || item.Status != "needs_you" || item.Question == nil {
			return nil, &DecisionProblem{Code: "stale", Message: fmt.Sprintf("%s: item %d of %s is not waiting on the owner now.", ToolDecide, arg.Item, bot.Name)}
		}
		if item.Question.EventID != arg.QuestionEvent {
			return nil, &DecisionProblem{Code: "stale", Message: fmt.Sprintf("%s: item %d of %s now asks a different question (event %s, not %s).", ToolDecide, arg.Item, bot.Name, item.Question.EventID, arg.QuestionEvent)}
		}
		asks := item.Question.Decisions
		if len(arg.Answers) != len(asks) {
			return nil, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %s must answer each of the %d asks of item %d once.", ToolDecide, where, len(asks), arg.Item)}
		}
		decision := Decision{
			Bot: strings.ToLower(bot.ID), BotName: bot.Name, Item: arg.Item, Title: item.Title,
			QuestionEvent: arg.QuestionEvent, Answers: make([]Answer, len(asks)),
		}
		for _, answer := range arg.Answers {
			if answer.Ask >= len(asks) {
				return nil, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: item %d has no ask %d.", ToolDecide, arg.Item, answer.Ask)}
			}
			ask := asks[answer.Ask]
			if len(answer.Choices) > 1 && (ask.Multi == nil || !*ask.Multi) {
				return nil, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: ask %d of item %d takes one choice.", ToolDecide, answer.Ask, arg.Item)}
			}
			labels := map[string]bool{}
			for _, reply := range ask.Replies {
				labels[reply.Label] = true
			}
			chosen := map[string]bool{}
			for _, choice := range answer.Choices {
				if !labels[choice] {
					return nil, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %q is not an option of ask %d of item %d.", ToolDecide, choice, answer.Ask, arg.Item)}
				}
				if chosen[choice] {
					return nil, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %q is chosen twice for ask %d of item %d.", ToolDecide, choice, answer.Ask, arg.Item)}
				}
				chosen[choice] = true
			}
			decision.Answers[answer.Ask] = Answer{Ask: answer.Ask, Question: ask.Question, Choices: append([]string(nil), answer.Choices...)}
		}
		out = append(out, decision)
	}
	return out, nil
}

// CanonicalInput is the exact string frozen in Agent Auth, or an error when it
// is over Agent Auth's limit.
func CanonicalInput(input DecideInput) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	// Agent Auth counts UTF-16 code units, so a character outside the BMP
	// counts twice.
	if n := len(utf16.Encode([]rune(string(raw)))); n > MaxApprovalInput {
		return "", fmt.Errorf("%s: the decisions take %d characters, over Agent Auth's %d; commit fewer at once", ToolDecide, n, MaxApprovalInput)
	}
	return string(raw), nil
}

// ParseInput reads a frozen input back. The executor runs only what it reads
// here from the operation Agent Auth returned.
func ParseInput(raw string) (DecideInput, error) {
	var input DecideInput
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		return DecideInput{}, fmt.Errorf("the approved operation is not a decide input: %w", err)
	}
	if len(input.Decisions) == 0 {
		return DecideInput{}, fmt.Errorf("the approved operation has no decisions")
	}
	for _, d := range input.Decisions {
		if !orca.IsUUID(d.Bot) || d.Item < 1 || !safeID.MatchString(d.QuestionEvent) || len(d.Answers) == 0 {
			return DecideInput{}, fmt.Errorf("the approved operation has an unreadable decision")
		}
	}
	return input, nil
}

// DecisionMessage is the mail one bot receives for one decision: only the
// decision and the approval that made it the owner's.
func DecisionMessage(approvalID string, d Decision) (subject, body string) {
	subject = fmt.Sprintf("Owner decision on item #%d", d.Item)
	var b strings.Builder
	fmt.Fprintf(&b, "The owner answered the question of event %s on item #%d:", d.QuestionEvent, d.Item)
	b.WriteString("\n")
	for _, answer := range d.Answers {
		fmt.Fprintf(&b, "- %s → %s\n", answer.Question, strings.Join(answer.Choices, ", "))
	}
	fmt.Fprintf(&b, "The owner approved this answer in Agent Auth (approval %s).\n", approvalID)
	return subject, b.String()
}

// QuestionDecision is question.decision in list_items: the device's record of a
// decision on that question. Status is pending, sending, sent, unknown (the
// send may have reached the bot), stale, failed (Orca refused the send),
// denied or expired; the URL and expiry are given while it is pending.
type QuestionDecision struct {
	ApprovalID  string   `json:"approval_id"`
	Status      string   `json:"status"`
	At          string   `json:"at"`
	Answers     []Answer `json:"answers"`
	ApprovalURL string   `json:"approval_url,omitempty"`
	ExpiresAt   string   `json:"expires_at,omitempty"`
}

// Open reports whether a question with this decision may be decided again: a
// denied, expired, stale or failed decision opens it again.
func (v QuestionDecision) Open() bool {
	switch v.Status {
	case "denied", "expired", "stale", "failed":
		return true
	}
	return false
}
