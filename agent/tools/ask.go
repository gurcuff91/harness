package tools

import (
	"context"
	"encoding/json"

	"github.com/gurcuff91/harness/types"
)

// Ask delivers a question with suggested answers. It does nothing by itself:
// the session ends the turn after a successful call (see Session.asked) and the
// frontends show the question from the call's arguments. When to ask is in the
// system prompt's "Asking the person" section.
func Ask() Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolAsk,
			Description: "Ask the person you are answering one question, with suggested answers, and end your turn (see \"Asking the person\" in your instructions). Call it alone and last.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"question": {
			"type": "string",
			"description": "The question"
		},
		"options": {
			"type": "array",
			"items": {
				"type": "string"
			},
			"minItems": 2,
			"maxItems": 4,
			"description": "2 to 4 short answers, each written as the person's own reply"
		}
	},
	"required": [
		"question",
		"options"
	]
}`),
		},
		Execute: func(_ context.Context, input json.RawMessage) (string, error) {
			if _, err := types.ParseQuestion(input); err != nil {
				return err.Error(), err
			}
			return "Question delivered. The answer arrives as a new prompt.", nil
		},
	}
}
