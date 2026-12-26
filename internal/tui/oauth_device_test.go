package tui

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gurcuff91/harness/client"
	"github.com/gurcuff91/harness/internal/tui/components"
)

// A fake server for the connect path: one subscription provider whose start
// names flow, and records the exchange and the connect it receives.
type oauthFake struct {
	mu        sync.Mutex
	exchanges []map[string]string
	connected bool
}

func newOAuthFake(t *testing.T, start string) (*oauthFake, *client.Client) {
	t.Helper()
	f := &oauthFake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/providers":
			io.WriteString(w, `[{"name":"sub","is_subscription":true,"credential_type":"oauth"}]`)
		case r.URL.Path == "/api/oauth/sub":
			var body map[string]string
			json.NewDecoder(r.Body).Decode(&body)
			if body["verifier_code"] == "" {
				io.WriteString(w, start)
				return
			}
			f.mu.Lock()
			f.exchanges = append(f.exchanges, body)
			f.mu.Unlock()
			io.WriteString(w, `{"type":"oauth","access_token":"T"}`)
		case strings.HasPrefix(r.URL.Path, "/api/providers/sub/connect"):
			f.mu.Lock()
			f.connected = true
			f.mu.Unlock()
			io.WriteString(w, `{"status":"ok"}`)
		default:
			io.WriteString(w, `[]`)
		}
	}))
	t.Cleanup(srv.Close)
	return f, client.New(strings.TrimPrefix(srv.URL, "http://"))
}

// Device code: the TUI shows the code to confirm, asks for nothing, and
// connects once the exchange (which waited for the approval) answers.
func TestConnectFollowsTheDeviceCodeFlow(t *testing.T) {
	f, c := newOAuthFake(t, `{"auth_url":"https://auth/x?code=AB-CD","verifier_code":"DEV","user_code":"AB-CD","flow":"device_code"}`)
	tu := newTestTUIForEvents()
	tu.client = c
	tu.openURL = func(string) {}
	tu.cmdConnect([]string{"sub"})
	if tu.pending != nil {
		t.Fatal("a device-code login asked for a value")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		done := f.connected
		f.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.connected || len(f.exchanges) != 1 || f.exchanges[0]["verifier_code"] != "DEV" {
		t.Fatalf("connected=%v exchanges=%v", f.connected, f.exchanges)
	}
	if got := screenText(tu); !strings.Contains(got, "AB-CD") || !strings.Contains(got, "https://auth/x?code=AB-CD") {
		t.Errorf("screen:\n%s", got)
	}
}

// Paste code (and an older server with no flow field): unchanged, the TUI
// waits for the pasted code.
func TestConnectPasteCodeStillAsks(t *testing.T) {
	for _, start := range []string{
		`{"auth_url":"https://a","verifier_code":"PKCE","flow":"paste_code"}`,
		`{"auth_url":"https://a","verifier_code":"PKCE"}`,
	} {
		_, c := newOAuthFake(t, start)
		tu := newTestTUIForEvents()
		tu.client = c
		tu.openURL = func(string) {}
		tu.editor = components.NewEditor(tu.tui, "ph")
		tu.cmdConnect([]string{"sub"})
		if tu.pending == nil || tu.pending.oauthVerifier != "PKCE" {
			t.Errorf("%s: pending = %+v", start, tu.pending)
		}
	}
}
