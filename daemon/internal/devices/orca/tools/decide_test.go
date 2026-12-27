package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/takezoh/agent-relay/daemon/internal/devices/orca"
)

const (
	decideBot   = "00000000-0000-4000-8000-000000000011"
	approvalID1 = "1798121199920-0123456789abcdef0123456789abcdef"
)

func boolPtr(b bool) *bool { return &b }

func liveFixture() map[string]LiveBot {
	return map[string]LiveBot{decideBot: {
		ID: decideBot, Name: "Developer",
		Items: map[int]orca.Item{
			12: {Number: 12, Title: "Rotate the certificate", Status: "needs_you", Question: &orca.ItemQuestion{
				EventID: "e100",
				Decisions: []orca.ItemDecision{
					{Question: "Merge and deploy now?", Replies: []orca.ItemReply{{Label: "Merge and deploy", Recommended: true}, {Label: "Merge only"}}},
					{Question: "Which checks?", Multi: boolPtr(true), Replies: []orca.ItemReply{{Label: "unit"}, {Label: "e2e"}, {Label: "perf"}}},
				},
			}},
			13: {Number: 13, Title: "Running", Status: "in_progress"},
		},
	}}
}

func TestParseDecideTakesDecisionsOrAnApprovalID(t *testing.T) {
	args, err := ParseDecide(json.RawMessage(`{"decisions":[{"bot":"` + decideBot + `","item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge only"]}]}]}`))
	if err != nil || len(args.Decisions) != 1 || args.Decisions[0].Item != 12 || args.Decisions[0].Answers[0].Choices[0] != "Merge only" {
		t.Fatalf("args = %+v err = %v", args, err)
	}
	args, err = ParseDecide(json.RawMessage(`{"approval_id":"` + approvalID1 + `"}`))
	if err != nil || args.ApprovalID != approvalID1 || args.Decisions != nil {
		t.Fatalf("args = %+v err = %v", args, err)
	}
	refused := map[string]string{
		`{}`:                                 "either",
		`{"decisions":[],"approval_id":"x"}`: "either",
		`{"approval_id":"not-an-id"}`:        "approval id",
		`{"decisions":[]}`:                   "1 to 20",
		`{"decisions":[{"bot":"b","item":0,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]}]}`:                                                                                  "at least 1",
		`{"decisions":[{"bot":"b","item":1,"question_event":"-x","answers":[{"ask":0,"choices":["a"]}]}]}`:                                                                                  "event id",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[]}]}`:                                                                                                           "non-empty",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":[]}]}]}`:                                                                                     "must not be empty",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]},{"ask":0,"choices":["b"]}]}]}`:                                                        "twice",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]},{"bot":"B","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]}]}`: "repeats",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}],"extra":1}]}`:                                                                        "unknown property",
		`{"decisions":[{"bot":"b","item":1,"answers":[{"ask":0,"choices":["a"]}]}]}`:                                                                                                        "required",
	}
	for raw, want := range refused {
		if _, err := ParseDecide(json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseDecide(%s) error = %v, want %q", raw, err, want)
		}
	}
}

func TestValidateDecisionsChecksTheLiveQuestion(t *testing.T) {
	arg := DecisionArg{Bot: strings.ToUpper(decideBot), Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{
		{Ask: 1, Choices: []string{"unit", "e2e"}},
		{Ask: 0, Choices: []string{"Merge only"}},
	}}
	got, problem := ValidateDecisions([]DecisionArg{arg}, liveFixture())
	if problem != nil {
		t.Fatalf("problem = %v", problem)
	}
	want := Decision{Bot: decideBot, BotName: "Developer", Item: 12, Title: "Rotate the certificate", QuestionEvent: "e100", Answers: []Answer{
		{Ask: 0, Question: "Merge and deploy now?", Choices: []string{"Merge only"}},
		{Ask: 1, Question: "Which checks?", Choices: []string{"unit", "e2e"}},
	}}
	gotJSON, _ := json.Marshal(got)
	wantJSON, _ := json.Marshal([]Decision{want})
	if string(gotJSON) != string(wantJSON) {
		t.Fatalf("decisions = %s\nwant %s", gotJSON, wantJSON)
	}

	cases := []struct {
		name string
		arg  DecisionArg
		code string
		text string
	}{
		{"unknown bot", DecisionArg{Bot: "00000000-0000-4000-8000-000000000099", Item: 12, QuestionEvent: "e100"}, "invalid_arguments", "unknown bot"},
		{"not needs you", DecisionArg{Bot: decideBot, Item: 13, QuestionEvent: "e100", Answers: arg.Answers}, "stale", "not waiting"},
		{"missing item", DecisionArg{Bot: decideBot, Item: 99, QuestionEvent: "e100", Answers: arg.Answers}, "stale", "not waiting"},
		{"new question", DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e099", Answers: arg.Answers}, "stale", "different question"},
		{"an ask unanswered", DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: arg.Answers[:1]}, "invalid_arguments", "each of the 2 asks"},
		{"no such ask", DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{{Ask: 0, Choices: []string{"Merge only"}}, {Ask: 5, Choices: []string{"x"}}}}, "invalid_arguments", "no ask 5"},
		{"not an option", DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{{Ask: 0, Choices: []string{"Ship it"}}, {Ask: 1, Choices: []string{"unit"}}}}, "invalid_arguments", "not an option"},
		{"two for a single ask", DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{{Ask: 0, Choices: []string{"Merge only", "Merge and deploy"}}, {Ask: 1, Choices: []string{"unit"}}}}, "invalid_arguments", "takes one choice"},
		{"a choice twice", DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{{Ask: 0, Choices: []string{"Merge only"}}, {Ask: 1, Choices: []string{"unit", "unit"}}}}, "invalid_arguments", "twice"},
	}
	for _, c := range cases {
		_, problem := ValidateDecisions([]DecisionArg{c.arg}, liveFixture())
		if problem == nil || problem.Code != c.code || !strings.Contains(problem.Message, c.text) {
			t.Errorf("%s: problem = %+v, want %s containing %q", c.name, problem, c.code, c.text)
		}
	}
}

func TestCanonicalInputRoundTripsAndRefusesTheAgentAuthLimit(t *testing.T) {
	decisions, _ := ValidateDecisions([]DecisionArg{{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{
		{Ask: 0, Choices: []string{"Merge only"}}, {Ask: 1, Choices: []string{"perf"}},
	}}}, liveFixture())
	input := DecideInput{Caller: "cf:duet/duet", Decisions: decisions}
	raw, err := CanonicalInput(input)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := CanonicalInput(input)
	if raw != again {
		t.Fatal("the canonical input must be deterministic")
	}
	parsed, err := ParseInput(raw)
	if err != nil || parsed.Caller != "cf:duet/duet" || len(parsed.Decisions) != 1 || parsed.Decisions[0].Answers[1].Choices[0] != "perf" {
		t.Fatalf("parsed = %+v err = %v", parsed, err)
	}

	big := input
	big.Decisions = append([]Decision(nil), decisions...)
	big.Decisions[0].Title = strings.Repeat("あ", MaxApprovalInput)
	if _, err := CanonicalInput(big); err == nil || !strings.Contains(err.Error(), "8192") {
		t.Fatalf("an input over 8192 characters must be refused: %v", err)
	}
	// Agent Auth counts UTF-16 code units: a character outside the BMP is two.
	astral := input
	astral.Decisions = append([]Decision(nil), decisions...)
	astral.Decisions[0].Title = strings.Repeat("😀", MaxApprovalInput/2)
	if _, err := CanonicalInput(astral); err == nil {
		t.Fatal("characters outside the BMP count twice toward the 8192 limit")
	}
	for _, bad := range []string{`{}`, `{"decisions":[{"bot":"not-a-uuid","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]}]}`, `nope`} {
		if _, err := ParseInput(bad); err == nil {
			t.Errorf("ParseInput(%s) must fail", bad)
		}
	}
}

func TestDecisionMessageCarriesOnlyTheDecision(t *testing.T) {
	subject, body := DecisionMessage(approvalID1, Decision{
		Bot: decideBot, Item: 12, QuestionEvent: "e100", Title: "Rotate the certificate",
		Answers: []Answer{{Ask: 0, Question: "Merge and deploy now?", Choices: []string{"Merge and deploy"}}, {Ask: 1, Question: "Which checks?", Choices: []string{"unit", "e2e"}}},
	}, false)
	if subject != "Owner decision on item #12" {
		t.Fatalf("subject = %q", subject)
	}
	want := "The owner answered the question of event e100 on item #12:\n" +
		"- Merge and deploy now? → Merge and deploy\n" +
		"- Which checks? → unit, e2e\n" +
		"The owner approved this answer in Agent Auth (approval " + approvalID1 + ").\n"
	if body != want {
		t.Fatalf("body = %q\nwant %q", body, want)
	}
}

func TestDecisionMessageFromBriefingKeepsEveryLineButTheLast(t *testing.T) {
	d := Decision{
		Bot: decideBot, Item: 12, QuestionEvent: "e100", Title: "Rotate the certificate",
		Answers: []Answer{{Ask: 0, Question: "Merge and deploy now?", Choices: []string{"Merge and deploy"}}, {Ask: 1, Question: "Which checks?", Choices: []string{"unit", "e2e"}}},
	}
	subject, body := DecisionMessage(approvalID1, d, true)
	if subject != "Owner decision on item #12" {
		t.Fatalf("subject = %q", subject)
	}
	want := "The owner answered the question of event e100 on item #12:\n" +
		"- Merge and deploy now? → Merge and deploy\n" +
		"- Which checks? → unit, e2e\n" +
		"The owner chose this answer on Agent Briefing's screen.\n"
	if body != want {
		t.Fatalf("body = %q\nwant %q", body, want)
	}
	if strings.Contains(body, approvalID1) || strings.Contains(body, "Agent Auth") {
		t.Fatalf("a direct message must not mention Agent Auth or an approval: %q", body)
	}
	_, decideBody := DecisionMessage(approvalID1, d, false)
	if strings.TrimSuffix(body, "The owner chose this answer on Agent Briefing's screen.\n") !=
		strings.TrimSuffix(decideBody, "The owner approved this answer in Agent Auth (approval "+approvalID1+").\n") {
		t.Fatalf("decide and briefing messages must share every earlier line:\n%q\n%q", decideBody, body)
	}
}

func TestParseAnswerChecksTheDecisionArrayShape(t *testing.T) {
	raw := `{"decisions":[{"bot":"` + decideBot + `","item":12,"question_event":"e100","answers":[{"ask":0,"choices":["Merge only"]}]}]}`
	args, err := ParseAnswer(json.RawMessage(raw))
	if err != nil || len(args) != 1 || args[0].Bot != decideBot || args[0].Item != 12 || args[0].Answers[0].Choices[0] != "Merge only" {
		t.Fatalf("args = %+v err = %v", args, err)
	}
	refused := map[string]string{
		`{}`:                                    "decisions",
		`null`:                                  "JSON object",
		`{"approval_id":"` + approvalID1 + `"}`: "unknown property",
		`{"decisions":[],"caller":"x"}`:         "unknown property",
		`{"decisions":[],"approval_id":"x"}`:    "unknown property",
		`{"caller":"ws:stub:agent-briefing/briefing","decisions":` + raw[len(`{"decisions":`):]: "unknown property",
		`{"decisions":[]}`: "1 to 20",
		`{"decisions":[{"bot":"b","item":0,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]}]}`:                                                                                  "at least 1",
		`{"decisions":[{"bot":"b","item":1,"question_event":"-x","answers":[{"ask":0,"choices":["a"]}]}]}`:                                                                                  "event id",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[]}]}`:                                                                                                           "non-empty",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":[]}]}]}`:                                                                                     "must not be empty",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]},{"ask":0,"choices":["b"]}]}]}`:                                                        "twice",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]},{"bot":"B","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]}]}`: "repeats",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}],"extra":1}]}`:                                                                        "unknown property",
		`{"decisions":[{"bot":"b","item":1,"answers":[{"ask":0,"choices":["a"]}]}]}`:                                                                                                        "required",
		`{"decisions":[{"bot":"b","item":1,"question_event":"e1","answers":[{"ask":0,"choices":["a"]}]}],"approval_id":"x"}`:                                                                "unknown property",
	}
	for raw, want := range refused {
		if _, err := ParseAnswer(json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ParseAnswer(%s) error = %v, want %q", raw, err, want)
		}
	}
}

func TestValidateDecisionIsThePerCardCheck(t *testing.T) {
	arg := DecisionArg{Bot: decideBot, Item: 12, QuestionEvent: "e100", Answers: []AnswerArg{
		{Ask: 1, Choices: []string{"unit", "e2e"}},
		{Ask: 0, Choices: []string{"Merge only"}},
	}}
	bot := liveFixture()[decideBot]
	got, problem := ValidateDecision(arg, bot, 0)
	if problem != nil || got.Bot != decideBot || got.Item != 12 || len(got.Answers) != 2 {
		t.Fatalf("decision = %+v problem = %+v", got, problem)
	}
	changed := arg
	changed.QuestionEvent = "e099"
	if _, problem := ValidateDecision(changed, bot, 3); problem == nil || problem.Code != "stale" || !strings.Contains(problem.Message, "different question") {
		t.Fatalf("changed event = %+v", problem)
	}
	bad := arg
	bad.Answers = []AnswerArg{{Ask: 0, Choices: []string{"Ship it"}}, {Ask: 1, Choices: []string{"unit"}}}
	if _, problem := ValidateDecision(bad, bot, 1); problem == nil || problem.Code != "invalid_arguments" || !strings.Contains(problem.Message, "not an option") {
		t.Fatalf("bad label = %+v", problem)
	}
}

func TestQuestionDecisionOpensAgainOnlyWhenNothingWasSent(t *testing.T) {
	for status, open := range map[string]bool{
		"pending": false, "sending": false, "sent": false, "unknown": false,
		"denied": true, "expired": true, "stale": true, "failed": true,
	} {
		if got := (QuestionDecision{Status: status}).Open(); got != open {
			t.Errorf("%s: open = %v, want %v", status, got, open)
		}
	}
}
