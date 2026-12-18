package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/agent"
	"github.com/gurcuff91/harness/agent/resources"
	"github.com/gurcuff91/harness/agent/store"
	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/logx"
)

// GET /api/sessions/{id}/info lists the queued prompts, in order, with the full
// text, the display text, the origin, the image count and the arrival time; an
// idle session reports an empty array, never null. A gateway that holds the
// first turn open makes the queue deterministic: no real model, no skips.
func TestSessionInfoListsTheQueuedPrompts(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			w.Write([]byte(`{"data":[{"id":"m"}]}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		fmt.Fprint(w, `data: {"choices":[{"delta":{"content":"ok"}}]}`+"\n\n")
		fmt.Fprint(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`+"\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer gw.Close()
	if err := admin.RegisterOpenAI("queue-info-gw", gw.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.UnregisterProvider("queue-info-gw") })
	// a real skill on disk, so the "skill:release" command queues a prompt that
	// has a display text of its own
	proj := t.TempDir()
	if err := os.MkdirAll(filepath.Join(proj, ".agents", "skills", "release"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "---\ndescription: Ship a release\n---\nFULL SKILL BODY: run the release script."
	if err := os.WriteFile(filepath.Join(proj, ".agents", "skills", "release", "SKILL.md"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	a := agent.New(agent.AgentOptions{Store: store.NewInMemoryStore(), ResourceLoader: resources.File()})
	defer a.Close()
	srv, err := Start(a, "", ServerOptions{Logger: logx.NewNilLogger(), KeepAgentOpen: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	c := client.New(srv.Addr())
	sess, err := c.CreateSession("queue-info-gw/m", proj, "")
	if err != nil {
		t.Fatal(err)
	}

	raw := func() string {
		resp, err := http.Get("http://" + srv.Addr() + "/api/sessions/" + sess.ID + "/info")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var m json.RawMessage
		if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
			t.Fatal(err)
		}
		return string(m)
	}

	// idle: an empty array, not null
	info, err := c.GetSessionInfo(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if info.Queue == nil || len(info.Queue) != 0 || !strings.Contains(raw(), `"queue":[]`) {
		t.Fatalf("an idle session must report \"queue\":[]: %s", raw())
	}

	// a turn in flight; two prompts wait behind it
	if _, err := c.SendPrompt(sess.ID, "running"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first turn never reached the gateway")
	}
	before := time.Now().UTC().Add(-time.Second)
	if _, err := c.ExecCommand(sess.ID, "skill:release", map[string]any{"prompt": "for v1.2"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SendPrompt(sess.ID, "second", client.PromptWithOrigin("slack:C0456")); err != nil {
		t.Fatal(err)
	}

	info, err = c.GetSessionInfo(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Busy || info.QueueDepth != 2 || len(info.Queue) != 2 {
		t.Fatalf("busy=%v depth=%d queue=%+v, want busy with two waiting", info.Busy, info.QueueDepth, info.Queue)
	}
	q := info.Queue
	if !strings.Contains(q[0].Text, "FULL SKILL BODY") || !strings.Contains(q[0].Text, "for v1.2") || q[0].DisplayText != "Skill:release for v1.2" || q[0].Origin != "user" || q[0].Images != 0 {
		t.Errorf("first queued = %+v", q[0])
	}
	if q[1].Text != "second" || q[1].DisplayText != "" || q[1].Origin != "slack:C0456" {
		t.Errorf("second queued = %+v", q[1])
	}
	if q[0].QueuedAt.Before(before) || q[0].QueuedAt.After(time.Now().UTC().Add(time.Second)) || !q[0].QueuedAt.Before(q[1].QueuedAt) && !q[0].QueuedAt.Equal(q[1].QueuedAt) {
		t.Errorf("arrival times %v / %v are not sane and in queue order", q[0].QueuedAt, q[1].QueuedAt)
	}
	if !strings.Contains(raw(), `"display_text":"Skill:release for v1.2"`) || strings.Contains(raw(), `"display_text":""`) {
		t.Errorf("display_text must be present when set and omitted when not: %s", raw())
	}

	// release: the queue drains and the list empties
	close(release)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		i, err := c.GetSessionInfo(sess.ID)
		if err == nil && !i.Busy && len(i.Queue) == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the queue never drained")
}
