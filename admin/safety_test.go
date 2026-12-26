package admin

import (
	"errors"
	"testing"

	"github.com/gurcuff91/harness/configstore"
	"github.com/gurcuff91/harness/internal/config"
)

// The stored safety identifier: shown by Get, an invalid value is ErrInvalid +
// ErrUnprocessable (422) and stores nothing, "" clears it.
func TestSettingsSafetyIdentifier(t *testing.T) {
	t.Cleanup(config.SwapStoresForTest(configstore.NewInMemoryStore(), configstore.NewInMemoryStore()))
	ad := New()
	defer ad.Close()
	if err := ad.Settings.SetSafetyIdentifier("u-1"); err != nil {
		t.Fatal(err)
	}
	if got := ad.Settings.Get().SafetyIdentifier; got != "u-1" {
		t.Fatalf("Get = %q", got)
	}
	err := ad.Settings.SetSafetyIdentifier("has space")
	if !errors.Is(err, ErrInvalid) || !errors.Is(err, ErrUnprocessable) || !errors.Is(err, config.ErrInvalidSafetyIdentifier) {
		t.Fatalf("err = %v", err)
	}
	if ad.Settings.Get().SafetyIdentifier != "u-1" {
		t.Fatal("an invalid value replaced the stored one")
	}
	if err := ad.Settings.SetSafetyIdentifier(""); err != nil || ad.Settings.Get().SafetyIdentifier != "" {
		t.Fatalf("clear: %v", err)
	}
}
