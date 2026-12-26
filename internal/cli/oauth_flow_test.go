package cli

import (
	"strings"
	"testing"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/types"
)

type fakeOAuth struct {
	start          admin.OAuthStartInfo
	gotCode, gotVf string
}

func (f *fakeOAuth) OAuthStartInfo(string) (admin.OAuthStartInfo, error) { return f.start, nil }
func (f *fakeOAuth) OAuthExchange(_, code, verifier string) (*types.Credentials, error) {
	f.gotCode, f.gotVf = code, verifier
	c := types.OAuthCredentials("T", "", 0, "")
	return &c, nil
}

// A device-code login shows the code to confirm, opens the URL, asks for
// NOTHING and waits on the exchange with the device code; a paste-code login
// still asks for the code.
func TestRunOAuthFollowsTheFlow(t *testing.T) {
	var opened string
	asked := 0
	prompt := func(string) (string, error) { asked++; return "PASTED", nil }
	open := func(u string) { opened = u }

	dev := &fakeOAuth{start: admin.OAuthStartInfo{AuthURL: "https://a/?code=AB-CD", VerifierCode: "DEV", UserCode: "AB-CD", Flow: "device_code"}}
	out, err := capture(t, func() error {
		_, err := runOAuth(dev, "meta-oauth", prompt, open)
		return err
	})
	if err != nil || asked != 0 || opened != "https://a/?code=AB-CD" || dev.gotVf != "DEV" || dev.gotCode != "" {
		t.Fatalf("device: err=%v asked=%d opened=%q exchange(%q,%q)", err, asked, opened, dev.gotCode, dev.gotVf)
	}
	if !strings.Contains(out, "AB-CD") || !strings.Contains(out, "https://a/?code=AB-CD") || strings.Contains(out, "paste") {
		t.Errorf("device output:\n%s", out)
	}

	paste := &fakeOAuth{start: admin.OAuthStartInfo{AuthURL: "https://b", VerifierCode: "PKCE", Flow: "paste_code"}}
	if _, err := capture(t, func() error { _, err := runOAuth(paste, "claude-oauth", prompt, open); return err }); err != nil {
		t.Fatal(err)
	}
	if asked != 1 || paste.gotCode != "PASTED" || paste.gotVf != "PKCE" {
		t.Errorf("paste: asked=%d exchange(%q,%q)", asked, paste.gotCode, paste.gotVf)
	}
}
