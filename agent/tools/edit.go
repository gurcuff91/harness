package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/gurcuff91/harness/types"
)

// editEntry is one replacement in the edits[] array.
type editEntry struct {
	OldText string `json:"old_text"`
	NewText string `json:"new_text"`
}

// editInput accepts two shapes (like PI): a single replacement via the flat
// old_text/new_text fields, or several via the edits[] array. Neither is
// required by the schema; Execute validates that exactly one shape is present
// and folds the flat form into a one-element array.
type editInput struct {
	Path string `json:"path" validate:"required"`
	// Edits/OldText/NewText deliberately carry NO validate:"required" tag —
	// they form an XOR (exactly one of the flat pair or the array), a
	// structural rule requireFields' simple presence check can't express and
	// isn't meant to. That rule stays exactly where it already lived, right
	// below, in Go.
	Edits   []editEntry `json:"edits,omitempty"`
	OldText string      `json:"old_text,omitempty"`
	NewText string      `json:"new_text,omitempty"`
}

// Edit returns the Edit tool. cwd is the session's logical working directory —
// a relative path the model passes resolves against it (see resolvePath); an
// absolute path is used as-is.
func Edit(cwd string) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        "Edit",
			Description: "Edit a file by exact text replacement; prefer it over rewriting the whole file. Each old_text must match exactly one place in the file (whitespace and newlines included): keep it minimal but unique. One change: old_text and new_text. Several in one file: edits, each matched against the ORIGINAL file, so keep them disjoint and merge nearby changes into one.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"path": {
			"type": "string",
			"description": "File to edit"
		},
		"old_text": {
			"type": "string",
			"description": "Text to find (single edit)"
		},
		"new_text": {
			"type": "string",
			"description": "Its replacement"
		},
		"edits": {
			"type": "array",
			"description": "Several replacements; use instead of old_text/new_text",
			"items": {
				"type": "object",
				"properties": {
					"old_text": {
						"type": "string",
						"description": "Text to find"
					},
					"new_text": {
						"type": "string",
						"description": "Its replacement"
					}
				},
				"required": [
					"old_text",
					"new_text"
				]
			}
		}
	},
	"required": [
		"path"
	]
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var args editInput
			if err := json.Unmarshal(input, &args); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			if err := requireFields(&args); err != nil {
				return err.Error(), err
			}
			// Dual shape: fold a flat old_text/new_text into the edits array. Reject
			// mixing both forms, or supplying neither.
			hasFlat := args.OldText != "" || args.NewText != ""
			hasArray := len(args.Edits) > 0
			switch {
			case hasFlat && hasArray:
				err := fmt.Errorf("provide either old_text/new_text or edits[], not both")
				return err.Error(), err
			case !hasFlat && !hasArray:
				err := fmt.Errorf("provide old_text/new_text for a single edit, or edits[] for multiple")
				return err.Error(), err
			case hasFlat:
				args.Edits = []editEntry{{OldText: args.OldText, NewText: args.NewText}}
			}

			path := resolvePath(cwd, args.Path)
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Sprintf("Error reading file: %v", err), err
			}

			// Strip BOM, remember line ending, match in LF space, then restore.
			bom, content := stripBOM(string(data))
			ending := detectLineEnding(content)
			normalized := normalizeToLF(content)

			reps := make([]editReplacement, len(args.Edits))
			for i, e := range args.Edits {
				reps[i] = editReplacement{OldText: e.OldText, NewText: e.NewText}
			}

			newNormalized, err := applyEdits(normalized, reps, path)
			if err != nil {
				return err.Error(), err
			}

			final := bom + restoreLineEndings(newNormalized, ending)
			// Preserve the original file mode instead of forcing 0644.
			mode := os.FileMode(0644)
			if info, statErr := os.Stat(path); statErr == nil {
				mode = info.Mode()
			}
			if err := os.WriteFile(path, []byte(final), mode); err != nil {
				return fmt.Sprintf("Error writing file: %v", err), err
			}

			n := len(args.Edits)
			plural := "s"
			if n == 1 {
				plural = ""
			}
			return fmt.Sprintf("Successfully replaced %d block%s in %s.", n, plural, path), nil
		},
	}
}
