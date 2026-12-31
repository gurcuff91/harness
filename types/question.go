package types

import (
	"encoding/json"
	"fmt"
	"strings"
)

// AskTool is the name of the built-in tool that asks the person a question and
// ends the turn. Frontends recognize a question by it, in a tool_call event or
// in a stored tool call, and read it with ParseQuestion.
const AskTool = "Ask"

// How many suggested answers a Question carries.
const (
	MinQuestionOptions = 2
	MaxQuestionOptions = 4
)

// Question is what the Ask tool delivers: a question and the answers it
// suggests. Choosing one is optional: any text is an answer, and it arrives as
// an ordinary prompt.
type Question struct {
	Question string   `json:"question"`
	Options  []string `json:"options"`
}

// ParseQuestion reads the arguments of an Ask call. It is the tool's own
// validation, so arguments it refuses were never asked (the model gets the
// error and calls again) and a frontend must not show them as a question.
func ParseQuestion(args []byte) (Question, error) {
	var q Question
	if err := json.Unmarshal(args, &q); err != nil {
		return Question{}, fmt.Errorf("question and options do not parse: %w", err)
	}
	q.Question = strings.TrimSpace(q.Question)
	if q.Question == "" {
		return Question{}, fmt.Errorf("question is required")
	}
	if n := len(q.Options); n < MinQuestionOptions || n > MaxQuestionOptions {
		return Question{}, fmt.Errorf("options must have %d to %d answers, got %d", MinQuestionOptions, MaxQuestionOptions, n)
	}
	for i, o := range q.Options {
		// One line each: they are buttons and list items.
		if o = strings.Join(strings.Fields(o), " "); o == "" {
			return Question{}, fmt.Errorf("option %d is empty", i+1)
		}
		q.Options[i] = o
	}
	return q, nil
}

// Text is the question as plain text (valid Markdown), its options numbered:
// what a frontend without buttons shows.
func (q Question) Text() string {
	var b strings.Builder
	b.WriteString(q.Question)
	b.WriteString("\n")
	for i, o := range q.Options {
		fmt.Fprintf(&b, "\n%d. %s", i+1, o)
	}
	return b.String()
}
