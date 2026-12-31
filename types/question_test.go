package types

import (
	"strings"
	"testing"
)

func TestParseQuestion(t *testing.T) {
	q, err := ParseQuestion([]byte(`{"question":" Which name? ","options":["GetUser"," Load\n User "]}`))
	if err != nil {
		t.Fatal(err)
	}
	if q.Question != "Which name?" || len(q.Options) != 2 || q.Options[1] != "Load User" {
		t.Errorf("question = %+v", q)
	}
	if got := q.Text(); got != "Which name?\n\n1. GetUser\n2. Load User" {
		t.Errorf("text = %q", got)
	}
}

func TestParseQuestionRefusesWhatCannotBeAsked(t *testing.T) {
	for args, want := range map[string]string{
		`{"question":"q"}`:                                         "2 to 4",
		`{"question":"q","options":["a"]}`:                         "got 1",
		`{"question":"q","options":["a","b","c","d","e"]}`:         "got 5",
		`{"question":"  ","options":["a","b"]}`:                    "question is required",
		`{"question":"q","options":["a"," \n"]}`:                   "option 2 is empty",
		`{"question":"q","options":"a, b"}`:                        "do not parse",
		`{"question":"q","options":[{"label":"a"},{"label":"b"}]}`: "do not parse",
		`{"_raw_":"{bad"}`:                                         "question is required",
		``:                                                         "do not parse",
	} {
		if _, err := ParseQuestion([]byte(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", args, err, want)
		}
	}
	if _, err := ParseQuestion([]byte(`{"question":"q","options":["a","b","c","d"]}`)); err != nil {
		t.Errorf("four options: %v", err)
	}
}
