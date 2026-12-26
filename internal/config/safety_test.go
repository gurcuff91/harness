package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/gurcuff91/harness/configstore"
)

func TestValidSafetyIdentifier(t *testing.T) {
	for v, ok := range map[string]bool{
		"a1b2c3": true, "user-42": true, "sha256:9f86d081": true, strings.Repeat("x", 64): true,
		strings.Repeat("x", 65): false, "has space": false, "tab\tx": false, "nl\n": false, "\x1b[31m": false, "ñandú": false,
	} {
		if err := ValidateSafetyIdentifier(v); (err == nil) != ok {
			t.Errorf("ValidateSafetyIdentifier(%q) = %v, want ok=%v", v, err, ok)
		}
	}
}

// Stored as a setting; an invalid value is refused and nothing is stored; an
// empty value clears it.
func TestSafetyIdentifierSetting(t *testing.T) {
	m := NewSettingsManager(configstore.NewInMemoryStore())
	if m.SafetyIdentifier() != "" {
		t.Fatal("not empty by default")
	}
	if err := m.SetSafetyIdentifier("bad value"); !errors.Is(err, ErrInvalidSafetyIdentifier) {
		t.Fatalf("err = %v", err)
	}
	if m.SafetyIdentifier() != "" {
		t.Fatal("an invalid value was stored")
	}
	if err := m.SetSafetyIdentifier("u-1"); err != nil || m.SafetyIdentifier() != "u-1" {
		t.Fatalf("set: %v, got %q", err, m.SafetyIdentifier())
	}
	if err := m.SetSafetyIdentifier(""); err != nil || m.SafetyIdentifier() != "" {
		t.Fatalf("clear: %v, got %q", err, m.SafetyIdentifier())
	}
}

// HARNESS_SAFETY_IDENTIFIER wins over the stored setting; an invalid variable
// is ignored (not sent), never a 400 later.
func TestEffectiveSafetyIdentifier(t *testing.T) {
	t.Cleanup(SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	t.Setenv(SafetyIdentifierEnv, "")
	if got := EffectiveSafetyIdentifier(); got != "" {
		t.Fatalf("got %q", got)
	}
	_ = GetSettingsManager().SetSafetyIdentifier("stored")
	if got := EffectiveSafetyIdentifier(); got != "stored" {
		t.Fatalf("got %q, want the setting", got)
	}
	t.Setenv(SafetyIdentifierEnv, "from-env")
	if got := EffectiveSafetyIdentifier(); got != "from-env" {
		t.Fatalf("got %q, want the env var", got)
	}
	t.Setenv(SafetyIdentifierEnv, "not valid")
	if got := EffectiveSafetyIdentifier(); got != "stored" {
		t.Fatalf("got %q, want an invalid env var ignored", got)
	}
	if SafetyIdentifierEnv != "HARNESS_SAFETY_IDENTIFIER" {
		t.Errorf("env var = %q", SafetyIdentifierEnv)
	}
}

// Clearing removes the entry from the store, rather than storing "".
func TestClearingTheSafetyIdentifierRemovesTheEntry(t *testing.T) {
	st := configstore.NewInMemoryStore()
	m := NewSettingsManager(st)
	_ = m.SetSafetyIdentifier("u-1")
	_ = m.SetSafetyIdentifier("")
	if _, found, _ := st.Get(nsCore, keySafetyIdentifier); found {
		t.Error("an empty value was stored instead of removed")
	}
}
