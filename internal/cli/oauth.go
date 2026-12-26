package cli

import (
	"fmt"

	"github.com/gurcuff91/harness/admin"
	"github.com/gurcuff91/harness/internal/browseropen"
	"github.com/gurcuff91/harness/types"
)

// RunOAuth drives a provider's native OAuth PKCE flow for the CLI through
// admin.Providers: OAuthStart gives the auth URL and PKCE verifier, the browser
// is opened (this CLI's own job — admin never does), the URL is printed as a
// fallback, and it blocks waiting for the user to paste back the authorization
// code, then OAuthExchange (with the SAME verifier) returns credentials. This
// is the blocking counterpart to the TUI's event-driven path, which drives the
// same two steps over the server's POST /api/oauth/{provider}.
//
// Requires an interactive TTY for the code paste; on a pipe/CI it returns an
// actionable error rather than blocking on input that will never arrive.
func RunOAuth(ad *admin.Admin, provName string) (*types.Credentials, error) {
	return runOAuth(ad.Providers, provName, PromptLine, browseropen.Open)
}

// oauthAPI is the part of admin.Providers a login uses.
type oauthAPI interface {
	OAuthStartInfo(provider string) (admin.OAuthStartInfo, error)
	OAuthExchange(provider, code, verifier string) (*types.Credentials, error)
}

// runOAuth is RunOAuth with its input and browser injected. It follows the
// flow the start names: "device_code" shows the code to confirm and waits for
// the approval (nothing is asked); anything else ("paste_code") asks for the
// code the page shows.
func runOAuth(api oauthAPI, provName string, prompt func(string) (string, error), open func(string)) (*types.Credentials, error) {
	st, err := api.OAuthStartInfo(provName)
	if err != nil {
		return nil, err
	}

	if st.Flow == "device_code" {
		fmt.Printf("\n🌐  Opening your browser to sign in...\n")
		fmt.Printf("    If it doesn't open, go to this URL:\n\n    %s\n\n", st.AuthURL)
		fmt.Printf("    Confirm this code there: %s\n\n", st.UserCode)
		fmt.Printf("    Waiting for the approval...\n")
		open(st.AuthURL)
		creds, err := api.OAuthExchange(provName, "", st.VerifierCode)
		if err != nil {
			return nil, fmt.Errorf("login failed: %w", err)
		}
		return creds, nil
	}

	fmt.Printf("\n🌐  Opening your browser to authenticate...\n")
	fmt.Printf("    If it doesn't open, paste this URL manually:\n\n    %s\n\n", st.AuthURL)
	fmt.Printf("    After logging in, the page shows an authorization code\n")
	fmt.Printf("    (the '?code=...' value). Copy and paste it here.\n\n")
	open(st.AuthURL)

	code, err := prompt("    Code: ")
	if err == ErrNoTTY {
		return nil, fmt.Errorf("OAuth needs an interactive terminal to paste the code — run 'harness connect %s' in a terminal", provName)
	}
	if err != nil {
		return nil, fmt.Errorf("reading code: %w", err)
	}

	creds, err := api.OAuthExchange(provName, code, st.VerifierCode)
	if err != nil {
		return nil, fmt.Errorf("token exchange failed: %w", err)
	}
	return creds, nil
}
