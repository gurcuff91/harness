package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gurcuff91/harness/types"
)

// MemoryEntry is one memory as seen by the tools (mirrors memory.Memory,
// redefined here so the tools package doesn't import the memory package).
type MemoryEntry struct {
	Slug      string  `json:"slug"`
	Global    bool    `json:"global"` // true if this is a cross-project (global) memory
	Content   string  `json:"content,omitempty"`
	Score     float64 `json:"score,omitempty"`
	CreatedAt int64   `json:"created_at"`
	UpdatedAt int64   `json:"updated_at"`
}

// MemorySearchResult is a paginated search response.
type MemorySearchResult struct {
	Total    int           `json:"total"`
	Returned int           `json:"returned"`
	Skip     int           `json:"skip"`
	Limit    int           `json:"limit"`
	Results  []MemoryEntry `json:"results"`
}

// MemoryStore is the interface the memory tools use. The concrete SQLite store
// (package memory) is injected by the agent at session creation, keeping the
// tools package free of the storage dependency. All operations are scoped to a
// working directory (cwd) so one project's memories never mix with another's.
type MemoryStore interface {
	Write(cwd, slug, content string, global bool) (created bool, err error)
	Search(cwd, query string, includeContent bool, skip, limit int) (MemorySearchResult, error)
	Delete(cwd, slug string, global bool) (bool, error)
}

// MemoWrite returns the tool that creates or updates a project memory.
func MemoWrite(store MemoryStore, cwd string) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolMemoWrite,
			Description: "Save a durable memory for future sessions: decisions, conventions, gotchas, architecture notes. Not transient task state or trivia. Write self-contained content. Reusing a slug overwrites it.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"slug": {
			"type": "string",
			"description": "Short unique id: letters, digits, '.', '_' and '-' (e.g. \"db-schema\")"
		},
		"content": {
			"type": "string",
			"description": "What to remember"
		},
		"global": {
			"type": "boolean",
			"description": "True only for cross-project knowledge (personal conventions, preferences): it then shows in every project. Default: this project only."
		}
	},
	"required": [
		"slug",
		"content"
	]
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var p struct {
				Slug    string `json:"slug" validate:"required"`
				Content string `json:"content" validate:"required"`
				Global  bool   `json:"global"`
			}
			if err := json.Unmarshal(input, &p); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			if err := requireFields(&p); err != nil {
				return err.Error(), err
			}
			created, err := store.Write(cwd, p.Slug, p.Content, p.Global)
			if err != nil {
				return "", err
			}
			scope := ""
			if p.Global {
				scope = " (global)"
			}
			if created {
				return fmt.Sprintf("Saved memory %q%s.", p.Slug, scope), nil
			}
			return fmt.Sprintf("Updated memory %q%s.", p.Slug, scope), nil
		},
	}
}

// MemoSearch returns the tool that recalls memories by full-text query. It
// returns the FULL matching memories (content included) ranked by relevance,
// paginated with skip/limit — so a single call both discovers and reads.
// Response is JSON.
func MemoSearch(store MemoryStore, cwd string) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolMemoSearch,
			Description: "Look up your saved memories for this project (global ones included). With query: full-text search, ranked by relevance. Without: all of them, most recently updated first. You need not know slugs. Use it to recover prior decisions, conventions and context when you lack them.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"query": {
			"type": "string",
			"description": "Keywords or phrase; omit to list all"
		},
		"include_content": {
			"type": "boolean",
			"description": "Default true; false returns only slugs and dates"
		},
		"skip": {
			"type": "integer",
			"description": "Offset (default 0)"
		},
		"limit": {
			"type": "integer",
			"description": "Page size (default 10)"
		}
	}
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var p struct {
				Query          string `json:"query"`
				IncludeContent *bool  `json:"include_content"`
				Skip           int    `json:"skip"`
				Limit          int    `json:"limit"`
			}
			if err := json.Unmarshal(input, &p); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			includeContent := true // default
			if p.IncludeContent != nil {
				includeContent = *p.IncludeContent
			}
			res, err := store.Search(cwd, p.Query, includeContent, p.Skip, p.Limit)
			if err != nil {
				return "", err
			}
			out, err := json.MarshalIndent(res, "", "  ")
			if err != nil {
				return "", fmt.Errorf("MemoSearch: encode result: %w", err)
			}
			return string(out), nil
		},
	}
}

// MemoDelete returns the tool that removes a memory by slug.
func MemoDelete(store MemoryStore, cwd string) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolMemoDelete,
			Description: "Delete a saved memory that is obsolete or was superseded.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"slug": {
			"type": "string",
			"description": "The memory's slug"
		},
		"global": {
			"type": "boolean",
			"description": "True for a global memory. Default false."
		}
	},
	"required": [
		"slug"
	]
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var p struct {
				Slug   string `json:"slug" validate:"required"`
				Global bool   `json:"global"`
			}
			if err := json.Unmarshal(input, &p); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			if err := requireFields(&p); err != nil {
				return err.Error(), err
			}
			ok, err := store.Delete(cwd, p.Slug, p.Global)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("No memory found with slug %q.", p.Slug), nil
			}
			return fmt.Sprintf("Deleted memory %q.", p.Slug), nil
		},
	}
}
