package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/gurcuff91/harness/types"
)

// ScheduleEntry is one scheduled prompt as seen by the agent (includes audit
// fields so ScheduleList gives the model context on what has run).
type ScheduleEntry struct {
	Slug    string `json:"slug"`
	Cron    string `json:"cron"`
	Prompt  string `json:"prompt"`
	Runs    int    `json:"runs"`
	LastRun int64  `json:"last_run,omitempty"` // Unix ms, 0 = never
}

// ScheduleStore is the interface the schedule tools use. The concrete store
// (package schedule) is injected by the agent, keeping this package free of the
// storage/cron dependency.
type ScheduleStore interface {
	// Set upserts a schedule; origin is the channel conversation it was
	// created from (zero for none — see Schedule's origin argument).
	Set(slug, cron, prompt, owner string, origin types.Origin) error
	// Delete removes a schedule only if it belongs to owner; a slug owned by
	// another session is treated as absent (false, nil) — no cross-session deletes.
	Delete(slug, owner string) (bool, error)
	// Entries returns only the schedules owned by owner — each session sees just
	// its own.
	Entries(owner string) []ScheduleEntry
}

// Schedule upserts a cron-scheduled prompt (create or edit by slug). owner is the
// id of the session this tool belongs to; the engine routes a fired prompt back
// to that session (empty for single-session frontends). It's captured here, not
// exposed to the model. origin, when not nil, returns the input-channel
// conversation the current turn came from (zero for none): a schedule created
// from a Slack or Telegram conversation fires back into it.
func Schedule(store ScheduleStore, owner string, origin func() types.Origin) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolSchedule,
			Description: "Create or update a prompt that runs on a cron schedule; it arrives later as a new prompt (see \"Scheduling\" in your instructions). Reusing a slug edits that schedule.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {
		"slug": {
			"type": "string",
			"description": "Short unique id: letters, digits, '.', '_' and '-' (e.g. \"daily-standup\")"
		},
		"cron": {
			"type": "string",
			"description": "5 fields (minute hour day-of-month month day-of-week; \"0 9 * * 1-5\" = weekdays 9am) or @hourly, @daily, @weekly, @monthly, @yearly, @every <duration> (e.g. @every 1h30m). Minimum interval: 1 minute."
		},
		"prompt": {
			"type": "string",
			"description": "The prompt to run"
		}
	},
	"required": [
		"slug",
		"cron",
		"prompt"
	]
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var p struct {
				Slug   string `json:"slug" validate:"required"`
				Cron   string `json:"cron" validate:"required"`
				Prompt string `json:"prompt" validate:"required"`
			}
			if err := json.Unmarshal(input, &p); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			if err := requireFields(&p); err != nil {
				return err.Error(), err
			}
			// store.Set independently re-validates slug/prompt presence and the
			// cron expression itself (ValidateCron) — that business validation
			// stays there; requireFields above only closes the presence gap
			// the tool itself never checked before this migration.
			var from types.Origin
			if origin != nil {
				from = origin()
			}
			if err := store.Set(p.Slug, p.Cron, p.Prompt, owner, from); err != nil {
				return "", err
			}
			return fmt.Sprintf("Scheduled %q (%s).", p.Slug, p.Cron), nil
		},
	}
}

// ScheduleList returns this session's schedules with their cron, prompt, and
// audit fields. owner scopes the listing so a session only sees its own.
func ScheduleList(store ScheduleStore, owner string) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolScheduleList,
			Description: "List this session's schedules: cron, prompt, run count and last run.",
			InputSchema: json.RawMessage(`{
	"type": "object",
	"properties": {}
}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			entries := store.Entries(owner)
			if len(entries) == 0 {
				return "No schedules.", nil
			}
			out, err := json.MarshalIndent(entries, "", "  ")
			if err != nil {
				return "", fmt.Errorf("ScheduleList: encode: %w", err)
			}
			return string(out), nil
		},
	}
}

// ScheduleDelete removes one of this session's scheduled prompts by slug. owner
// scopes it: a slug owned by another session is reported as not found (no-op).
func ScheduleDelete(store ScheduleStore, owner string) Tool {
	return Tool{
		Def: types.ToolDef{
			Name:        ToolScheduleDelete,
			Description: "Delete a scheduled prompt by its slug when it is no longer needed.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"slug":{"type":"string","description":"The schedule slug to delete"}},"required":["slug"]}`),
		},
		Execute: func(ctx context.Context, input json.RawMessage) (string, error) {
			var p struct {
				Slug string `json:"slug" validate:"required"`
			}
			if err := json.Unmarshal(input, &p); err != nil {
				return fmt.Sprintf("Error parsing input: %v", err), err
			}
			if err := requireFields(&p); err != nil {
				return err.Error(), err
			}
			ok, err := store.Delete(p.Slug, owner)
			if err != nil {
				return "", err
			}
			if !ok {
				return fmt.Sprintf("No schedule found with slug %q.", p.Slug), nil
			}
			return fmt.Sprintf("Deleted schedule %q.", p.Slug), nil
		},
	}
}
