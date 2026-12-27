package tools

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

// ToolAnswer sends the owner's answers, chosen on Agent Briefing's screen, to
// the bots. Only Agent Briefing's device may call it.
const ToolAnswer = "answer"

// MaxDecisions is the most decisions one answer call carries.
const MaxDecisions = 20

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

// Decision is a decision checked against the live item: what a send carries.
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

// Input is what a send record keeps: the verified caller and the checked
// decisions. Its JSON is deterministic (struct field order).
type Input struct {
	Caller    string     `json:"caller"`
	Decisions []Decision `json:"decisions"`
}

// Key names one question of one item of one bot.
func (d Decision) Key() string { return QuestionKey(d.Bot, d.Item, d.QuestionEvent) }

// QuestionKey is the record key of a question: bot id, item number, event id.
func QuestionKey(bot string, item int, event string) string {
	return fmt.Sprintf("%s/%d/%s", strings.ToLower(strings.TrimSpace(bot)), item, event)
}

// ParseAnswer validates answer arguments. It checks shape only; the live items
// are checked by ValidateDecision.
func ParseAnswer(raw json.RawMessage) ([]DecisionArg, error) {
	props, err := objectProps(raw, ToolAnswer, "decisions")
	if err != nil {
		return nil, err
	}
	rawDecisions, ok := props["decisions"]
	if !ok {
		return nil, fmt.Errorf("%s: decisions is required", ToolAnswer)
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(rawDecisions, &entries); err != nil || len(entries) < 1 || len(entries) > MaxDecisions {
		return nil, fmt.Errorf("%s: decisions must be an array of 1 to %d objects", ToolAnswer, MaxDecisions)
	}
	args := make([]DecisionArg, 0, len(entries))
	seen := map[string]bool{}
	for i, entry := range entries {
		where := fmt.Sprintf("decisions[%d]", i)
		decision, err := parseDecision(entry, where)
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s/%d", strings.ToLower(decision.Bot), decision.Item)
		if seen[key] {
			return nil, fmt.Errorf("%s: %s repeats item %d of bot %s", ToolAnswer, where, decision.Item, decision.Bot)
		}
		seen[key] = true
		args = append(args, decision)
	}
	return args, nil
}

func parseDecision(raw json.RawMessage, where string) (DecisionArg, error) {
	props, err := objectProps(raw, ToolAnswer+": "+where, "bot", "item", "question_event", "answers")
	if err != nil {
		return DecisionArg{}, err
	}
	for _, name := range []string{"bot", "item", "question_event", "answers"} {
		if _, ok := props[name]; !ok {
			return DecisionArg{}, fmt.Errorf("%s: %s.%s is required", ToolAnswer, where, name)
		}
	}
	var decision DecisionArg
	if decision.Bot, err = rawString(props["bot"], ToolAnswer, where+".bot"); err != nil {
		return DecisionArg{}, err
	}
	if strings.TrimSpace(decision.Bot) == "" {
		return DecisionArg{}, fmt.Errorf("%s: %s.bot must be a non-empty string", ToolAnswer, where)
	}
	if decision.Item, err = rawInt(props["item"], ToolAnswer, where+".item"); err != nil {
		return DecisionArg{}, err
	}
	if decision.Item < 1 {
		return DecisionArg{}, fmt.Errorf("%s: %s.item must be at least 1", ToolAnswer, where)
	}
	if decision.QuestionEvent, err = rawString(props["question_event"], ToolAnswer, where+".question_event"); err != nil {
		return DecisionArg{}, err
	}
	if !safeID.MatchString(decision.QuestionEvent) {
		return DecisionArg{}, fmt.Errorf("%s: %s.question_event is not an event id", ToolAnswer, where)
	}
	var answers []json.RawMessage
	if err := json.Unmarshal(props["answers"], &answers); err != nil || len(answers) < 1 {
		return DecisionArg{}, fmt.Errorf("%s: %s.answers must be a non-empty array", ToolAnswer, where)
	}
	seenAsk := map[int]bool{}
	for j, rawAnswer := range answers {
		at := fmt.Sprintf("%s.answers[%d]", where, j)
		answerProps, err := objectProps(rawAnswer, ToolAnswer+": "+at, "ask", "choices")
		if err != nil {
			return DecisionArg{}, err
		}
		if _, ok := answerProps["ask"]; !ok {
			return DecisionArg{}, fmt.Errorf("%s: %s.ask is required", ToolAnswer, at)
		}
		if _, ok := answerProps["choices"]; !ok {
			return DecisionArg{}, fmt.Errorf("%s: %s.choices is required", ToolAnswer, at)
		}
		var answer AnswerArg
		if answer.Ask, err = rawInt(answerProps["ask"], ToolAnswer, at+".ask"); err != nil {
			return DecisionArg{}, err
		}
		if answer.Ask < 0 {
			return DecisionArg{}, fmt.Errorf("%s: %s.ask must be at least 0", ToolAnswer, at)
		}
		if seenAsk[answer.Ask] {
			return DecisionArg{}, fmt.Errorf("%s: %s answers ask %d twice", ToolAnswer, where, answer.Ask)
		}
		seenAsk[answer.Ask] = true
		if answer.Choices, err = rawStrings(answerProps["choices"], ToolAnswer, at+".choices"); err != nil {
			return DecisionArg{}, err
		}
		if len(answer.Choices) < 1 {
			return DecisionArg{}, fmt.Errorf("%s: %s.choices must not be empty", ToolAnswer, at)
		}
		decision.Answers = append(decision.Answers, answer)
	}
	return decision, nil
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

// ValidateDecision checks one decision against its bot's live Needs-you items:
// the item asks the question named by question_event, every ask of it is
// answered once, each choice is one of that ask's labels, and more than one
// choice only where the ask allows several.
func ValidateDecision(arg DecisionArg, bot LiveBot, index int) (Decision, *DecisionProblem) {
	where := fmt.Sprintf("decisions[%d]", index)
	item, ok := bot.Items[arg.Item]
	if !ok || item.Status != "needs_you" || item.Question == nil {
		return Decision{}, &DecisionProblem{Code: "stale", Message: fmt.Sprintf("%s: item %d of %s is not waiting on the owner now.", ToolAnswer, arg.Item, bot.Name)}
	}
	if item.Question.EventID != arg.QuestionEvent {
		return Decision{}, &DecisionProblem{Code: "stale", Message: fmt.Sprintf("%s: item %d of %s now asks a different question (event %s, not %s).", ToolAnswer, arg.Item, bot.Name, item.Question.EventID, arg.QuestionEvent)}
	}
	asks := item.Question.Decisions
	if len(arg.Answers) != len(asks) {
		return Decision{}, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %s must answer each of the %d asks of item %d once.", ToolAnswer, where, len(asks), arg.Item)}
	}
	decision := Decision{
		Bot: strings.ToLower(bot.ID), BotName: bot.Name, Item: arg.Item, Title: item.Title,
		QuestionEvent: arg.QuestionEvent, Answers: make([]Answer, len(asks)),
	}
	for _, answer := range arg.Answers {
		if answer.Ask >= len(asks) {
			return Decision{}, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: item %d has no ask %d.", ToolAnswer, arg.Item, answer.Ask)}
		}
		ask := asks[answer.Ask]
		if len(answer.Choices) > 1 && (ask.Multi == nil || !*ask.Multi) {
			return Decision{}, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: ask %d of item %d takes one choice.", ToolAnswer, answer.Ask, arg.Item)}
		}
		labels := map[string]bool{}
		for _, reply := range ask.Replies {
			labels[reply.Label] = true
		}
		chosen := map[string]bool{}
		for _, choice := range answer.Choices {
			if !labels[choice] {
				return Decision{}, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %q is not an option of ask %d of item %d.", ToolAnswer, choice, answer.Ask, arg.Item)}
			}
			if chosen[choice] {
				return Decision{}, &DecisionProblem{Code: "invalid_arguments", Message: fmt.Sprintf("%s: %q is chosen twice for ask %d of item %d.", ToolAnswer, choice, answer.Ask, arg.Item)}
			}
			chosen[choice] = true
		}
		decision.Answers[answer.Ask] = Answer{Ask: answer.Ask, Question: ask.Question, Choices: append([]string(nil), answer.Choices...)}
	}
	return decision, nil
}

// CanonicalInput is the exact string a send record keeps.
func CanonicalInput(input Input) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ParseInput reads a record's input back; the executor sends only what it
// reads here.
func ParseInput(raw string) (Input, error) {
	var input Input
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		return Input{}, fmt.Errorf("the record's input is not readable: %w", err)
	}
	if len(input.Decisions) == 0 {
		return Input{}, fmt.Errorf("the record's input has no decisions")
	}
	for _, d := range input.Decisions {
		if !orca.IsUUID(d.Bot) || d.Item < 1 || !safeID.MatchString(d.QuestionEvent) || len(d.Answers) == 0 {
			return Input{}, fmt.Errorf("the record's input has an unreadable decision")
		}
	}
	return input, nil
}

// DecisionMessage is the mail one bot receives for one decision: only the
// decision and where the owner chose it.
func DecisionMessage(d Decision) (subject, body string) {
	subject = fmt.Sprintf("Owner decision on item #%d", d.Item)
	var b strings.Builder
	fmt.Fprintf(&b, "The owner answered the question of event %s on item #%d:", d.QuestionEvent, d.Item)
	b.WriteString("\n")
	for _, answer := range d.Answers {
		fmt.Fprintf(&b, "- %s → %s\n", answer.Question, strings.Join(answer.Choices, ", "))
	}
	b.WriteString("The owner chose this answer on Agent Briefing's screen.\n")
	return subject, b.String()
}

// QuestionDecision is question.decision in list_items: the device's record of
// an answer to that question. Status is sending, sent, unknown (the send may
// have reached the bot), stale (the question changed first) or failed (it was
// not sent).
type QuestionDecision struct {
	Status  string   `json:"status"`
	At      string   `json:"at"`
	Answers []Answer `json:"answers"`
}

// Open reports whether a question with this decision may be answered again:
// one whose answer went stale or was not sent.
func (v QuestionDecision) Open() bool {
	return v.Status == "stale" || v.Status == "failed"
}
