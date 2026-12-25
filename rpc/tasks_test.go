//go:build unix

package rpc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
)

// A gateway whose model launches a background Bash command on "LAUNCH <cmd>" and
// answers anything else (a tool result, a notice) with "ok".
func taskGateway(t *testing.T) string {
	t.Helper()
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		var body struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "text/event-stream")
		last, role := "", ""
		if n := len(body.Messages); n > 0 {
			last, role = fmt.Sprint(body.Messages[n-1].Content), body.Messages[n-1].Role
		}
		if role != "tool" && strings.Contains(last, "LAUNCH ") {
			cmd := strings.TrimSpace(last[strings.Index(last, "LAUNCH ")+7:])
			args, _ := json.Marshal(map[string]any{"command": cmd, "background": true})
			enc, _ := json.Marshal(string(args))
			fmt.Fprintf(w, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c0","type":"function","function":{"name":"Bash","arguments":%s}}]}}]}`+"\n\n", enc)
		} else {
			fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`+"\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(gw.Close)
	prov := "rpc-" + strings.ToLower(strings.NewReplacer("/", "-", "_", "-").Replace(t.Name()))
	if err := admin.RegisterOpenAI(prov, gw.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider(prov) })
	return prov + "/m"
}

func nextEvent(t *testing.T, c *client, typ string, within time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case e := <-c.events:
			if e["type"] == typ {
				return e
			}
		case <-deadline:
			t.Fatalf("no %s event within %v", typ, within)
		}
	}
}

func aliveCmd(tag string) bool {
	out, _ := exec.Command("pgrep", "-f", "-x", tag).Output()
	return strings.TrimSpace(string(out)) != ""
}

// Over RPC: a background command is announced (task_start with its pid and log),
// is in the session's live state, and when it ends by itself task_stop carries
// the exit code, and the model is told with a prompt the client sees echoed as
// ONE line.
func TestATaskOverRPCHasItsEventsStateAndNotice(t *testing.T) {
	model := taskGateway(t)
	c := start(t)
	c.initialize(memStoreConfig())
	var d agent.SessionDetail
	c.must("session/new", SessionNewParams{CWD: t.TempDir(), Model: model}, &d)
	c.must("session/prompt", SessionPromptParams{ID: d.ID, Text: "LAUNCH sleep 1.2; exit 4"}, nil)

	st := nextEvent(t, c, "task_start", 10*time.Second)
	name := fmt.Sprint(st["name"])
	if name == "" || st["pid"] == nil || !strings.HasSuffix(fmt.Sprint(st["log"]), ".log") {
		t.Fatalf("task_start = %v", st)
	}
	var info SessionInfoResult
	c.must("session/info", SessionIDParams{ID: d.ID}, &info)
	if len(info.Session.Tasks) != 1 || info.Session.Tasks[0].Name != name || info.Session.Tasks[0].PID == 0 {
		t.Fatalf("session/info tasks = %+v, want the live task %s", info.Session.Tasks, name)
	}

	stop := nextEvent(t, c, "task_stop", 15*time.Second)
	if stop["name"] != name || stop["result"] != "exited" || fmt.Sprint(stop["exit"]) != "4" || !strings.HasSuffix(fmt.Sprint(stop["log"]), ".log") {
		t.Fatalf("task_stop = %v", stop)
	}
	echo := nextEvent(t, c, "received_prompt", 10*time.Second)
	attrs, _ := echo["origin_attrs"].(map[string]any)
	if echo["origin"] != "task" || attrs["name"] != name || fmt.Sprint(attrs["exit"]) != "4" || !strings.HasPrefix(fmt.Sprint(echo["text"]), "task:"+name+" exit 4 (failed)") {
		t.Errorf("the notice is echoed as %v, want one line `task:%s exit 4 (failed) …`", echo, name)
	}
	if strings.Contains(fmt.Sprint(echo["text"]), "<task") || strings.Contains(fmt.Sprint(echo["text"]), "<origin") {
		t.Errorf("the client was shown the raw envelope: %v", echo["text"])
	}
	// a FRESH value: decoding into the previous one would keep its list, because
	// the field is omitted (omitempty) when there are no tasks
	var after SessionInfoResult
	c.must("session/info", SessionIDParams{ID: d.ID}, &after)
	if len(after.Session.Tasks) != 0 {
		t.Errorf("an ended task is still in the state: %+v", after.Session.Tasks)
	}
}

// Closing a session over RPC kills the task's whole tree and the client SEES it
// end: task_stop with result "cancelled", delivered before the watcher goes.
func TestClosingASessionOverRPCKillsTheTasksAndDeliversTheStop(t *testing.T) {
	model := taskGateway(t)
	base := strconv.Itoa(40000 + os.Getpid()%9000*10)
	c := start(t)
	c.initialize(memStoreConfig())
	var d agent.SessionDetail
	c.must("session/new", SessionNewParams{CWD: t.TempDir(), Model: model}, &d)
	c.must("session/prompt", SessionPromptParams{ID: d.ID, Text: "LAUNCH sleep " + base + " & sleep " + base + "1; wait"}, nil)
	st := nextEvent(t, c, "task_start", 10*time.Second)
	time.Sleep(500 * time.Millisecond)
	if !aliveCmd("sleep " + base) {
		t.Fatal("the task's processes never started")
	}
	c.must("session/close", SessionIDParams{ID: d.ID}, nil)
	stop := nextEvent(t, c, "task_stop", 10*time.Second)
	if stop["name"] != st["name"] || stop["result"] != "cancelled" {
		t.Errorf("task_stop = %v, want cancelled", stop)
	}
	if _, has := stop["exit"]; has {
		t.Errorf("a cancelled task has no exit code: %v", stop)
	}
	time.Sleep(400 * time.Millisecond)
	if aliveCmd("sleep "+base) || aliveCmd("sleep "+base+"1") {
		t.Error("closing the session left the task running")
		exec.Command("pkill", "-9", "-f", "sleep "+base).Run()
	}
}

// `tasks` rides in the session detail and is omitted when there are none.
func TestSessionDetailCarriesTasksAndOmitsThemWhenNone(t *testing.T) {
	b, _ := json.Marshal(SessionInfoResult{Session: agent.SessionDetail{Tasks: []agent.Task{{Name: "a-b", PID: 7, Log: "/tmp/x.log"}}}})
	if !strings.Contains(string(b), `"tasks":[{"name":"a-b","pid":7,"log":"/tmp/x.log"`) {
		t.Errorf("tasks missing: %s", b)
	}
	b, _ = json.Marshal(agent.SessionDetail{})
	if strings.Contains(string(b), "tasks") {
		t.Errorf("tasks must be omitted when none: %s", b)
	}
}
