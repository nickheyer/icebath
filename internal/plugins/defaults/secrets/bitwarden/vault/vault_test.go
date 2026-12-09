package vault

import (
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/vault"
)

// TestRunErrorScrubsTheTextBwWrites checks the failed call error: lock and session words mean a locked vault, and the rest of the text
// loses its CSI and OSC sequences, including an OSC that bw left open together with the text after it.
func TestRunErrorScrubsTheTextBwWrites(t *testing.T) {
	for _, text := range []string{"Vault is locked.", "\x1b[31mYour session has expired.\x1b[0m", "Session key is invalid."} {
		if err := runError(text); !errors.Is(err, vault.ErrLocked) {
			t.Errorf("%q gives %v, want the locked vault error", text, err)
		}
	}
	for text, want := range map[string]string{
		"Not found.\x1b]0;half title":         "bw stopped with an error: Not found.",
		"\x1b[1mNot found\x1b[22m":            "bw stopped with an error: Not found.",
		"Bad item\x1b]8;;https://x\x07 here.": "bw stopped with an error: Bad item here.",
		"":                                    "bw stopped with an error: ",
	} {
		if err := runError(text); err == nil || err.Error() != want {
			t.Errorf("%q gives %v, want %q", text, err, want)
		}
	}
}

// TestErrorsQuoteTheStartOfTheTextBwWrites checks the cut of the upstream errors: a failed call quotes the first 200 characters of the
// scrubbed text and still reads a lock or a session past them, and a failed unlock quotes the first 200 characters of the trimmed text
// and looks for the sign-in failure in those characters only.
func TestErrorsQuoteTheStartOfTheTextBwWrites(t *testing.T) {
	long := strings.Repeat("é", 199) + "xy"
	for text, want := range map[string]string{
		long:                          "bw stopped with an error: " + strings.Repeat("é", 199) + "x.",
		"\x1b[31m" + long + "\x1b[0m": "bw stopped with an error: " + strings.Repeat("é", 199) + "x.",
		strings.Repeat("c", 200):      "bw stopped with an error: " + strings.Repeat("c", 200) + ".",
	} {
		if err := runError(text); err == nil || err.Error() != want {
			t.Errorf("%q gives %v, want %q", text, err, want)
		}
	}
	if err := runError(long + " Vault is locked."); !errors.Is(err, vault.ErrLocked) {
		t.Errorf("a lock named past the quoted text gives %v, want the locked vault error", err)
	}
	for text, want := range map[string]string{
		long:                                 "Bitwarden did not unlock: " + strings.Repeat("é", 199) + "x.",
		" \n\x1c\x1b[1m" + long + "\x1b[22m": "Bitwarden did not unlock: " + strings.Repeat("é", 199) + "x.",
		long + " You are not logged in.":     "Bitwarden did not unlock: " + strings.Repeat("é", 199) + "x.",
		strings.Repeat("d", 170) + " You are not logged in.": "Bitwarden did not unlock: bw is not signed in. Run bw login in a terminal once, then unlock again.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("%q gives %v, want %q", text, err, want)
		}
	}
}

// TestUnlockErrorScrubsTheTextBwWrites checks the failed unlock error: the text loses its CSI and OSC sequences and the whitespace that
// Python trims at both ends, a sign-in failure gets the bw login hint, and empty text gets a fixed sentence.
func TestUnlockErrorScrubsTheTextBwWrites(t *testing.T) {
	for text, want := range map[string]string{
		"\x1b[1mYou are not logged in.\x1b[22m": "Bitwarden did not unlock: bw is not signed in. Run bw login in a terminal once, then unlock again.",
		"":                                      "Bitwarden did not unlock: bw did not return a session key.",
		"\x1c Invalid master password. \x1f":    "Bitwarden did not unlock: Invalid master password.",
		"Invalid master password\x1b]0;":        "Bitwarden did not unlock: Invalid master password.",
		"\x1b]2;unterminated":                   "Bitwarden did not unlock: bw did not return a session key.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("%q gives %v, want %q", text, err, want)
		}
	}
}
