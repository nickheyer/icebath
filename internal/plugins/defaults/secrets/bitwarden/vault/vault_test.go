package vault

import (
	"errors"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/vault"
)

// Verify runError maps lock/session messages to vault.ErrLocked and strips CSI/OSC ANSI sequences.
func TestRunErrorScrubsTheTextBwWrites(t *testing.T) {
	for _, text := range []string{"Vault is locked.", "\x1b[31mYour session has expired.\x1b[0m", "Session key is invalid."} {
		if err := runError(text); !errors.Is(err, vault.ErrLocked) {
			t.Errorf("runError(%q) = %v, want vault.ErrLocked", text, err)
		}
	}
	for text, want := range map[string]string{
		"Not found.\x1b]0;half title":         "bw stopped with an error: Not found.",
		"\x1b[1mNot found\x1b[22m":            "bw stopped with an error: Not found.",
		"Bad item\x1b]8;;https://x\x07 here.": "bw stopped with an error: Bad item here.",
		"":                                    "bw stopped with an error: ",
	} {
		if err := runError(text); err == nil || err.Error() != want {
			t.Errorf("runError(%q) = %v, want %q", text, err, want)
		}
	}
}

// Verify error truncation at 200 runes while still detecting lock/session keywords beyond the truncation limit in runError.
func TestErrorsQuoteTheStartOfTheTextBwWrites(t *testing.T) {
	long := strings.Repeat("é", 199) + "xy"
	for text, want := range map[string]string{
		long:                          "bw stopped with an error: " + strings.Repeat("é", 199) + "x.",
		"\x1b[31m" + long + "\x1b[0m": "bw stopped with an error: " + strings.Repeat("é", 199) + "x.",
		strings.Repeat("c", 200):      "bw stopped with an error: " + strings.Repeat("c", 200) + ".",
	} {
		if err := runError(text); err == nil || err.Error() != want {
			t.Errorf("runError(%q) = %v, want %q", text, err, want)
		}
	}
	if err := runError(long + " Vault is locked."); !errors.Is(err, vault.ErrLocked) {
		t.Errorf("runError with trailing lock = %v, want vault.ErrLocked", err)
	}
	for text, want := range map[string]string{
		long:                                 "Bitwarden did not unlock: " + strings.Repeat("é", 199) + "x.",
		" \n\x1c\x1b[1m" + long + "\x1b[22m": "Bitwarden did not unlock: " + strings.Repeat("é", 199) + "x.",
		long + " You are not logged in.":     "Bitwarden did not unlock: " + strings.Repeat("é", 199) + "x.",
		strings.Repeat("d", 170) + " You are not logged in.": "Bitwarden did not unlock: bw is not signed in. Run bw login in a terminal once, then unlock again.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("unlockError(%q) = %v, want %q", text, err, want)
		}
	}
}

// Verify unlockError scrubs ANSI sequences and whitespace, adds a bw login hint when unauthenticated, and handles empty output.
func TestUnlockErrorScrubsTheTextBwWrites(t *testing.T) {
	for text, want := range map[string]string{
		"\x1b[1mYou are not logged in.\x1b[22m": "Bitwarden did not unlock: bw is not signed in. Run bw login in a terminal once, then unlock again.",
		"":                                      "Bitwarden did not unlock: bw did not return a session key.",
		"\x1c Invalid master password. \x1f":    "Bitwarden did not unlock: Invalid master password.",
		"Invalid master password\x1b]0;":        "Bitwarden did not unlock: Invalid master password.",
		"\x1b]2;unterminated":                   "Bitwarden did not unlock: bw did not return a session key.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("unlockError(%q) = %v, want %q", text, err, want)
		}
	}
}
