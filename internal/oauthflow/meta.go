package oauthflow

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gurcuff91/harness/types"
)

// Meta's login for a Muse Code subscription (provider meta-oauth): the OAuth
// device-code grant (RFC 8628), MEASURED live against Muse Code 1.5.5
// (docs/plans/2026-12-26-meta-oauth-design.md). No PKCE and no scope: only
// Muse Code's public client id. The person approves a code in a browser while
// Exchange polls; the answer is an access token with no refresh token and no
// expiry.

const (
	metaAuthBase = "https://auth.meta.com"
	// metaClientID is Muse Code's public client id (a public client, like the
	// ones claude-oauth and codex-oauth use).
	metaClientID = "1031625952748946"
	// MetaUserAgent is what Muse Code sends on its login and mint calls.
	MetaUserAgent = "muse-build/0.1.0"

	metaDeviceGrant = "urn:ietf:params:oauth:grant-type:device_code"
	// metaLoginWindow bounds Exchange when the device authorization gave no
	// expiry (it gave 600 s live).
	metaLoginWindow = 15 * time.Minute
)

// Flow kinds a frontend reads from a start: what the person does next.
const (
	// FlowPasteCode: open the URL, then paste back the code the page shows.
	FlowPasteCode = "paste_code"
	// FlowDeviceCode: open the URL and confirm UserCode there; nothing is
	// pasted, Exchange waits for the approval.
	FlowDeviceCode = "device_code"
)

// StartInfo is a start's whole answer: what every flow returns, plus what a
// device-code flow adds.
type StartInfo struct {
	AuthURL      string
	VerifierCode string
	// UserCode is the code the person confirms in the browser (device flow).
	UserCode string
	// Flow is FlowPasteCode or FlowDeviceCode.
	Flow string
}

// DeviceFlow is implemented by a flow that uses the device-code grant: it
// starts with the whole answer. Exchange then ignores its code argument and
// waits for the approval.
type DeviceFlow interface {
	OauthFlow
	StartDevice() (StartInfo, error)
}

type metaOauthFlow struct {
	authBase string
	// pollEvery turns the server's interval (seconds) into the wait between
	// polls; tests shorten it.
	pollEvery func(seconds int) time.Duration
}

// NewMetaOauthFlow returns Meta's device-code login.
func NewMetaOauthFlow() OauthFlow {
	return &metaOauthFlow{authBase: metaAuthBase, pollEvery: func(s int) time.Duration { return time.Duration(s) * time.Second }}
}

var metaHTTP = &http.Client{Timeout: 30 * time.Second}

// metaPost sends a form to the auth server the way Muse Code does.
func (f *metaOauthFlow) metaPost(path string, form url.Values) (int, []byte, error) {
	req, err := http.NewRequest("POST", f.authBase+path, strings.NewReader(form.Encode()))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", MetaUserAgent)
	resp, err := metaHTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, b, err
}

// StartDevice requests a device code.
func (f *metaOauthFlow) StartDevice() (StartInfo, error) {
	status, body, err := f.metaPost("/oidc/device/authorization/", url.Values{"client_id": {metaClientID}})
	if err != nil {
		return StartInfo{}, fmt.Errorf("device authorization: %w", err)
	}
	if status != http.StatusOK {
		return StartInfo{}, fmt.Errorf("device authorization HTTP %d: %s", status, body)
	}
	var d struct {
		DeviceCode              string `json:"device_code"`
		UserCode                string `json:"user_code"`
		VerificationURI         string `json:"verification_uri"`
		VerificationURIComplete string `json:"verification_uri_complete"`
	}
	if err := json.Unmarshal(body, &d); err != nil || d.DeviceCode == "" || d.UserCode == "" || d.VerificationURI == "" {
		return StartInfo{}, fmt.Errorf("device authorization response missing device_code, user_code or verification_uri")
	}
	u := d.VerificationURIComplete
	if u == "" {
		u = d.VerificationURI
	}
	return StartInfo{AuthURL: u, VerifierCode: d.DeviceCode, UserCode: d.UserCode, Flow: FlowDeviceCode}, nil
}

// Start implements OauthFlow: the URL to open and the device code.
func (f *metaOauthFlow) Start() (authURL, verifierCode string, err error) {
	st, err := f.StartDevice()
	return st.AuthURL, st.VerifierCode, err
}

// Exchange waits for the person to approve: it polls the token endpoint with
// the device code (verifierCode) every interval — wider on slow_down — until
// a token comes back, the login is denied or expires, or the window ends. code
// is ignored: nothing is pasted in this flow.
func (f *metaOauthFlow) Exchange(_ string, deviceCode string) (*types.Credentials, error) {
	if deviceCode == "" {
		return nil, fmt.Errorf("device code is required")
	}
	interval := 1
	deadline := time.Now().Add(metaLoginWindow)
	form := url.Values{"grant_type": {metaDeviceGrant}, "device_code": {deviceCode}, "client_id": {metaClientID}}
	for time.Now().Before(deadline) {
		time.Sleep(f.pollEvery(interval))
		status, body, err := f.metaPost("/oidc/device/token/", form)
		if err != nil {
			return nil, fmt.Errorf("device token: %w", err)
		}
		var tr struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			ErrorDesc   string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &tr)
		switch {
		case status == http.StatusOK && tr.AccessToken != "":
			// No refresh token and no expiry come back: the token is used until
			// Meta refuses it (then: connect again).
			creds := types.OAuthCredentials(tr.AccessToken, "", 0, "")
			return &creds, nil
		case tr.Error == "authorization_pending":
			continue
		case tr.Error == "slow_down":
			interval += 5
			continue
		case tr.Error != "":
			return nil, fmt.Errorf("login %s: %s", tr.Error, tr.ErrorDesc)
		default:
			return nil, fmt.Errorf("device token HTTP %d: %s", status, body)
		}
	}
	return nil, fmt.Errorf("login expired_token: the code was not approved in time")
}
