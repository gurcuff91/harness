package oauthflow

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMetaAuth answers like auth.meta.com did live: the device authorization,
// then authorization_pending until `approveAfter` polls, then a token (or a
// final error).
type fakeMetaAuth struct {
	*httptest.Server
	mu           sync.Mutex
	polls        int
	approveAfter int
	final        string // "" = approve; else an error code (access_denied, expired_token)
	forms        []url.Values
	uas          []string
}

func newFakeMetaAuth(t *testing.T, approveAfter int, final string) *fakeMetaAuth {
	t.Helper()
	f := &fakeMetaAuth{approveAfter: approveAfter, final: final}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		form, _ := url.ParseQuery(string(b))
		f.mu.Lock()
		f.forms = append(f.forms, form)
		f.uas = append(f.uas, r.UserAgent())
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/oidc/device/authorization/":
			io.WriteString(w, `{"device_code":"DEV-123","user_code":"XMML-CTFH","verification_uri":"https://auth.meta.com/oauth/device/","verification_uri_complete":"https://auth.meta.com/oauth/device/?code=XMML-CTFH","expires_in":600,"interval":1}`)
		case "/oidc/device/token/":
			f.mu.Lock()
			f.polls++
			n := f.polls
			f.mu.Unlock()
			if n <= f.approveAfter {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"authorization_pending","error_description":"User has not yet completed authorization."}`)
				return
			}
			if f.final != "" {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"`+f.final+`","error_description":"no"}`)
				return
			}
			io.WriteString(w, `{"access_token":"ACCESS-TOKEN","token_type":"Bearer"}`)
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func metaFlowFor(f *fakeMetaAuth) *metaOauthFlow {
	return &metaOauthFlow{authBase: f.URL, pollEvery: func(int) time.Duration { return time.Millisecond }}
}

// Start asks for a device code with Muse Code's public client id and NO scope
// or PKCE, and answers the URL to open, the device code to hand back, the code
// the person confirms, and that this flow needs nothing pasted.
func TestMetaDeviceStart(t *testing.T) {
	f := newFakeMetaAuth(t, 0, "")
	st, err := metaFlowFor(f).StartDevice()
	if err != nil {
		t.Fatal(err)
	}
	if st.AuthURL != "https://auth.meta.com/oauth/device/?code=XMML-CTFH" || st.VerifierCode != "DEV-123" || st.UserCode != "XMML-CTFH" || st.Flow != FlowDeviceCode {
		t.Errorf("start = %+v", st)
	}
	form := f.forms[0]
	if form.Get("client_id") != metaClientID || form.Get("scope") != "" || form.Get("code_challenge") != "" {
		t.Errorf("device authorization form = %v", form)
	}
	if !strings.HasPrefix(f.uas[0], "muse-build/") {
		t.Errorf("User-Agent = %q", f.uas[0])
	}
	// Start() (the plain interface) answers the same URL and device code.
	u, v, err := metaFlowFor(f).Start()
	if err != nil || u != st.AuthURL || v != "DEV-123" {
		t.Errorf("Start = %q %q %v", u, v, err)
	}
}

// Exchange polls with the device code until the person approves, then returns
// oauth credentials holding the access token (there is no refresh token).
func TestMetaDeviceExchangePollsUntilApproved(t *testing.T) {
	f := newFakeMetaAuth(t, 3, "")
	creds, err := metaFlowFor(f).Exchange("ignored", "DEV-123")
	if err != nil {
		t.Fatal(err)
	}
	if creds.AccessToken != "ACCESS-TOKEN" || creds.RefreshToken != "" || creds.Type != "oauth" {
		t.Errorf("creds = %+v", creds)
	}
	if f.polls != 4 {
		t.Errorf("polls = %d, want 4 (3 pending + 1 approved)", f.polls)
	}
	last := f.forms[len(f.forms)-1]
	if last.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || last.Get("device_code") != "DEV-123" || last.Get("client_id") != metaClientID {
		t.Errorf("token form = %v", last)
	}
}

// A denied or expired login ends the wait with an error naming it.
func TestMetaDeviceExchangeDeniedOrExpired(t *testing.T) {
	for _, code := range []string{"access_denied", "expired_token"} {
		f := newFakeMetaAuth(t, 1, code)
		_, err := metaFlowFor(f).Exchange("", "DEV-123")
		if err == nil || !strings.Contains(err.Error(), code) {
			t.Errorf("%s: err = %v", code, err)
		}
	}
	if _, err := metaFlowFor(newFakeMetaAuth(t, 0, "")).Exchange("", ""); err == nil {
		t.Error("an empty device code was accepted")
	}
}

// slow_down widens the interval (RFC 8628 §3.5) and the wait keeps going.
func TestMetaDeviceSlowDown(t *testing.T) {
	var seen []int
	f := newFakeMetaAuth(t, 0, "")
	calls := 0
	f.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"slow_down"}`)
			return
		}
		io.WriteString(w, `{"access_token":"T","token_type":"Bearer"}`)
	})
	fl := &metaOauthFlow{authBase: f.URL, pollEvery: func(s int) time.Duration { seen = append(seen, s); return time.Millisecond }}
	if _, err := fl.Exchange("", "D"); err != nil {
		t.Fatal(err)
	}
	if len(seen) < 2 || seen[1] <= seen[0] {
		t.Errorf("intervals = %v, want the second wider than the first", seen)
	}
}

func TestForMetaOAuth(t *testing.T) {
	fl, err := For("meta-oauth")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := fl.(DeviceFlow); !ok {
		t.Error("meta-oauth's flow is not a DeviceFlow")
	}
	for _, p := range []string{"claude-oauth", "codex-oauth"} {
		f, _ := For(p)
		if _, ok := f.(DeviceFlow); ok {
			t.Errorf("%s became a device flow", p)
		}
	}
}
