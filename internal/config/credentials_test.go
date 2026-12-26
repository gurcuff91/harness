package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gurcuff91/harness/configstore"
)

// newTestCreds builds a CredentialsManager over a FileStore on a temp file
// seeded with initial (empty string = no file). Returns the file path too,
// so a test can open a second, independent manager on the same file —
// standing in for another harness process.
func newTestCreds(t *testing.T, initial string) (*CredentialsManager, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credentials.json")
	if initial != "" {
		if err := os.WriteFile(path, []byte(initial), 0600); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	return credsAt(t, path), path
}

// credsAt opens an independent CredentialsManager (own FileStore, own
// in-memory snapshot) on path.
func credsAt(t *testing.T, path string) *CredentialsManager {
	t.Helper()
	fs, err := configstore.NewFileStore(path, 0600)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	return NewCredentialsManager(fs)
}

// TestCredentialValidation checks per-type required fields.
func TestCredentialValidation(t *testing.T) {
	m, _ := newTestCreds(t, "")
	bad := map[string]ProviderCredential{
		"unknown-type":     {Type: "bogus"},
		"empty-type":       {Type: ""},
		"apikey-missing":   {Type: "api_key"},
		"oauth-no-access":  {Type: "oauth", RefreshToken: "r", ExpiresAt: 1},
		"oauth-no-refresh": {Type: "oauth", AccessToken: "a", ExpiresAt: 1},
		"oauth-no-expiry":  {Type: "oauth", AccessToken: "a", RefreshToken: "r"},
	}
	for name, c := range bad {
		if err := m.SetCredential(name, c); err == nil {
			t.Errorf("%s: expected error", name)
		} else if !errors.Is(err, ErrInvalidCredential) {
			t.Errorf("%s: expected ErrInvalidCredential, got %v", name, err)
		}
		if _, ok, _ := m.Credential(name); ok {
			t.Errorf("%s: invalid credential was persisted", name)
		}
	}
	// subscription_type is optional for oauth.
	good := map[string]ProviderCredential{
		"api":   {Type: "api_key", APIKey: "k"},
		"oauth": {Type: "oauth", AccessToken: "a", RefreshToken: "r", ExpiresAt: 1},
	}
	for name, c := range good {
		if err := m.SetCredential(name, c); err != nil {
			t.Errorf("%s: expected accepted, got %v", name, err)
		}
	}
}

// TestCredentialRoundTrip verifies typed store/load/delete across a reload.
func TestCredentialRoundTrip(t *testing.T) {
	m, path := newTestCreds(t, "")
	m.SetCredential("minimax", ProviderCredential{Type: "api_key", APIKey: "kb_x"})
	m.SetCredential("claude-oauth", ProviderCredential{
		Type: "oauth", AccessToken: "at", RefreshToken: "rt", ExpiresAt: 123, SubscriptionType: "team",
	})

	m2 := credsAt(t, path)
	if c, ok, _ := m2.Credential("minimax"); !ok || c.APIKey != "kb_x" {
		t.Errorf("minimax not persisted: %+v", c)
	}
	if c, ok, _ := m2.Credential("claude-oauth"); !ok || c.AccessToken != "at" || c.SubscriptionType != "team" {
		t.Errorf("oauth not persisted: %+v", c)
	}
	if err := m2.DeleteCredential("minimax"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, ok, _ := m2.Credential("minimax"); ok {
		t.Errorf("minimax still present after delete")
	}
}

// TestCredentialCrossProcessReload is the regression test for the reported
// multi-instance bug: one CredentialsManager writes (simulating e.g. an
// OAuth token refresh, or a fresh /connect, in another harness process); a
// SECOND, independent manager instance already pointed at the same file must
// see the update on its very next read — WITHOUT needing to be recreated
// (the old bug: each manager cached its first load() forever, so every other
// running instance kept using stale — for OAuth, already-redeemed and thus
// invalid — credentials until the process restarted).
func TestCredentialCrossProcessReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "credentials.json")

	writer := credsAt(t, path)
	reader := credsAt(t, path)

	// Reader sees nothing yet — matches the writer's empty initial state.
	if _, ok, _ := reader.Credential("claude-oauth"); ok {
		t.Fatalf("reader should see no credential before the writer's first write")
	}

	if err := writer.SetCredential("claude-oauth", ProviderCredential{
		Type: "oauth", AccessToken: "at-1", RefreshToken: "rt-1", ExpiresAt: 111,
	}); err != nil {
		t.Fatalf("writer.SetCredential: %v", err)
	}
	// Force the mtime forward deterministically — some filesystems have
	// coarse mtime resolution (1s), which would make this test flaky if it
	// relied on wall-clock elapsed time between the two writes instead.
	bumpMtime(t, path, 2*time.Second)

	got, ok, _ := reader.Credential("claude-oauth")
	if !ok || got.AccessToken != "at-1" {
		t.Fatalf("reader did not pick up the writer's credential via reloadIfStale: %+v ok=%v", got, ok)
	}

	// A second write (simulating a token refresh in the other process) must
	// also propagate — this isn't a one-shot "load once more" fix.
	if err := writer.SetCredential("claude-oauth", ProviderCredential{
		Type: "oauth", AccessToken: "at-2", RefreshToken: "rt-2", ExpiresAt: 222,
	}); err != nil {
		t.Fatalf("writer.SetCredential (2nd): %v", err)
	}
	bumpMtime(t, path, 4*time.Second)

	got, ok, _ = reader.Credential("claude-oauth")
	if !ok || got.AccessToken != "at-2" {
		t.Fatalf("reader did not pick up the SECOND write: %+v ok=%v", got, ok)
	}
}

// bumpMtime advances path's mtime by delta beyond its current mtime, then
// waits for that new mtime to actually land on disk. Used to make
// reloadIfStale's mtime comparison deterministic in tests regardless of the
// filesystem's mtime resolution or how fast the test runs.
func bumpMtime(t *testing.T, path string, delta time.Duration) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	newTime := info.ModTime().Add(delta)
	if err := os.Chtimes(path, newTime, newTime); err != nil {
		t.Fatalf("chtimes %s: %v", path, err)
	}
}

// TestCredentialTypedGetters verifies APIKey/OAuth return only matching types.
func TestCredentialTypedGetters(t *testing.T) {
	m, _ := newTestCreds(t, `{"providers":{
		"minimax":{"type":"api_key","api_key":"k"},
		"claude-oauth":{"type":"oauth","access_token":"a","refresh_token":"r","expires_at":1}
	}}`)
	// APIKey returns the key only for api_key credentials.
	if k, ok, _ := m.APIKey("minimax"); !ok || k != "k" {
		t.Errorf("APIKey(minimax) = %q,%v", k, ok)
	}
	if _, ok, _ := m.APIKey("claude-oauth"); ok {
		t.Errorf("APIKey should not return an oauth credential")
	}
	// OAuth returns only oauth credentials.
	if c, ok, _ := m.OAuth("claude-oauth"); !ok || c.AccessToken != "a" {
		t.Errorf("OAuth(claude-oauth) = %+v,%v", c, ok)
	}
	if _, ok, _ := m.OAuth("minimax"); ok {
		t.Errorf("OAuth should not return an api_key credential")
	}
}

// An oauth credential is either refreshable (refresh token AND expiry) or a
// login with neither — Meta's device-code login gives only an access token,
// with no refresh and no expiry (measured). Half of a refreshable one is
// still refused.
func TestOAuthCredentialRefreshableOrNot(t *testing.T) {
	for name, c := range map[string]struct {
		cred ProviderCredential
		ok   bool
	}{
		"refreshable":            {ProviderCredential{Type: "oauth", AccessToken: "a", RefreshToken: "r", ExpiresAt: 1}, true},
		"no refresh, no expiry":  {ProviderCredential{Type: "oauth", AccessToken: "a"}, true},
		"refresh without expiry": {ProviderCredential{Type: "oauth", AccessToken: "a", RefreshToken: "r"}, false},
		"expiry without refresh": {ProviderCredential{Type: "oauth", AccessToken: "a", ExpiresAt: 1}, false},
		"no access token":        {ProviderCredential{Type: "oauth", RefreshToken: "r", ExpiresAt: 1}, false},
	} {
		if err := validateCredential(c.cred); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", name, err, c.ok)
		}
	}
}
