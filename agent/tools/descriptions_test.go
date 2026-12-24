package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// paramDescriptions flattens a tool's parameter descriptions ("files.path" for
// a nested one).
func paramDescriptions(t *testing.T, tl Tool) map[string]string {
	t.Helper()
	var sch struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(tl.Def.InputSchema, &sch); err != nil {
		t.Fatalf("%s: invalid schema: %v", tl.Def.Name, err)
	}
	out := map[string]string{}
	var walk func(prefix string, props map[string]json.RawMessage)
	walk = func(prefix string, props map[string]json.RawMessage) {
		for k, raw := range props {
			var p struct {
				Description string `json:"description"`
				Items       struct {
					Properties map[string]json.RawMessage `json:"properties"`
				} `json:"items"`
			}
			_ = json.Unmarshal(raw, &p)
			out[prefix+k] = p.Description
			walk(k+".", p.Items.Properties)
		}
	}
	walk("", sch.Properties)
	return out
}

// The built-in tools' text was shortened (v0.141.3) so each fact is said ONCE:
// what belongs to a parameter lives in that parameter, the description keeps
// when to use the tool, when not, and how the result comes back. These are the
// rules a model needs to use each tool correctly; a later trim must not drop
// one. Measured before and after on two models (see AGENTS.md).
func TestBuiltinToolTextKeepsWhatAModelNeeds(t *testing.T) {
	need := func(name, where, text string, wants ...string) {
		t.Helper()
		for _, w := range wants {
			if !strings.Contains(text, w) {
				t.Errorf("%s %s lost %q:\n%s", name, where, w, text)
			}
		}
	}

	bash := Bash(t.TempDir())
	bp := paramDescriptions(t, bash)
	need("Bash", "description", bash.Def.Description, "Do NOT use it to read, write or edit files", "use Fetch", "truncated to the last 2000 lines or 50KB", "temp file")
	// How a task ends and how to stop it is said ONCE, in the "Background tasks"
	// section; the parameter says what it returns and points there.
	need("Bash", "background", bp["background"], "background task", "name", "PID", "log", "you are told when it ends", "Background tasks", "No timeout")
	need("Bash", "timeout", bp["timeout"], "default 30", "Ignored with background")

	edit := Edit(t.TempDir())
	ep := paramDescriptions(t, edit)
	need("Edit", "description", edit.Def.Description, "exact text replacement", "exactly one place", "whitespace and newlines included", "minimal but unique", "ORIGINAL file", "disjoint")
	need("Edit", "edits", ep["edits"], "instead of old_text/new_text")

	fetch := Fetch(nil)
	fp := paramDescriptions(t, fetch)
	need("Fetch", "description", fetch.Def.Description, "Prefer it over curl/wget", "ONE way", "body, json, form or files", "4xx/5xx are errors", "first 2000 lines or 50KB")
	need("Fetch", "download_to", fp["download_to"], "raw response bytes", "binary-safe", "instead of returning text")
	need("Fetch", "follow_redirects", fp["follow_redirects"], "Default true", "3xx", "Location")
	need("Fetch", "prompt", fp["prompt"], "instead of the raw response", "one extra model call", "Ignored with download_to")
	need("Fetch", "json", fp["json"], "JSON body")
	need("Fetch", "files", fp["files"], "multipart/form-data")

	read := ReadFile(t.TempDir())
	need("Read", "description", read.Def.Description, "image", "offset and limit", "Prefer it over cat/head/tail")
}

// A parameter's rule is said in the parameter, not again in the description:
// the duplication was the cost being removed.
func TestBuiltinToolDescriptionsDoNotRepeatTheirParameters(t *testing.T) {
	for name, c := range map[string]struct {
		tool   Tool
		absent []string
	}{
		"Fetch": {Fetch(nil), []string{"download_to", "follow_redirects", "'prompt'", "Condensing"}},
		"Bash":  {Bash(t.TempDir()), []string{"'background'", "'timeout'", "Background:"}},
	} {
		for _, a := range c.absent {
			if strings.Contains(c.tool.Def.Description, a) {
				t.Errorf("%s description repeats its parameter (%q):\n%s", name, a, c.tool.Def.Description)
			}
		}
	}
}
