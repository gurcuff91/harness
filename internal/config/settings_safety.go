package config

import (
	"errors"
	"fmt"
	"os"
)

// The safety identifier: an opaque, stable id of the END USER that a provider
// may require (Meta can make it mandatory per team, 400 without it) so it can
// act on one abusive user without blocking the whole account. Harness never
// generates one. Three layers, the explicit one wins: the SDK
// (agent.AgentOptions.SafetyIdentifier) > HARNESS_SAFETY_IDENTIFIER > this
// stored setting. Design:
// docs/plans/2026-12-27-openai-responses-custom-and-safety-identifier-design.md.

// SafetyIdentifierEnv is the environment variable of the middle layer.
const SafetyIdentifierEnv = "HARNESS_SAFETY_IDENTIFIER"

const keySafetyIdentifier = "safety_identifier"

// MaxSafetyIdentifierLen is the longest value accepted (Meta's limit).
const MaxSafetyIdentifierLen = 64

// ErrInvalidSafetyIdentifier: a value that is too long, or not printable ASCII
// without spaces.
var ErrInvalidSafetyIdentifier = errors.New("invalid safety identifier")

// ValidateSafetyIdentifier accepts "" (none) or 1–64 printable ASCII
// characters with no spaces: it travels in a JSON body to a provider, and a
// value a provider would refuse must fail when it is configured, never as a
// 400 in the middle of a session.
func ValidateSafetyIdentifier(v string) error {
	if len(v) > MaxSafetyIdentifierLen {
		return fmt.Errorf("%w: longer than %d characters", ErrInvalidSafetyIdentifier, MaxSafetyIdentifierLen)
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c <= ' ' || c > '~' {
			return fmt.Errorf("%w: only printable ASCII, no spaces", ErrInvalidSafetyIdentifier)
		}
	}
	return nil
}

// SafetyIdentifier returns the stored safety identifier ("" when unset).
func (m *SettingsManager) SafetyIdentifier() string {
	var v string
	m.getJSON(nsCore, keySafetyIdentifier, &v)
	return v
}

// SetSafetyIdentifier validates and stores it; "" clears it.
func (m *SettingsManager) SetSafetyIdentifier(v string) error {
	if err := ValidateSafetyIdentifier(v); err != nil {
		return err
	}
	if v == "" {
		return m.store.Delete(nsCore, keySafetyIdentifier)
	}
	return m.setJSON(nsCore, keySafetyIdentifier, v)
}

// EffectiveSafetyIdentifier is the value the two lower layers give:
// HARNESS_SAFETY_IDENTIFIER when it is set to a valid value, else the stored
// setting. An invalid variable is ignored rather than sent (a provider would
// 400 on it mid-session); the SDK layer, when set, overrides both.
func EffectiveSafetyIdentifier() string {
	if v := os.Getenv(SafetyIdentifierEnv); v != "" && ValidateSafetyIdentifier(v) == nil {
		return v
	}
	return GetSettingsManager().SafetyIdentifier()
}
