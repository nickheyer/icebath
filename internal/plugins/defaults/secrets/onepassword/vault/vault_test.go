package vault

import (
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/vault"
)

// TestErrorsQuoteTheStartOfTheTextOpWrites verifies error scrubbing, truncation at 200 characters, and locked-vault detection.
func TestErrorsQuoteTheStartOfTheTextOpWrites(t *testing.T) {
	long := strings.Repeat("e", 199) + "xy"
	for text, want := range map[string]string{
		"":                                      "1Password did not unlock: op did not return a session token.",
		"\x1b[31m[ERROR]\x1b[0m bad password\n": "1Password did not unlock: [ERROR] bad password.",
		" \x1c" + long:                          "1Password did not unlock: " + strings.Repeat("e", 199) + "x.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("unlockError(%q) = %v, want %q", text, err, want)
		}
	}
	if err := runError("\x1b[1m"+long+"\x1b[0m", false); err == nil || err.Error() != "op failed: "+strings.Repeat("e", 199)+"x." {
		t.Errorf("runError(long) = %v, want truncated error", err)
	}
	if err := runError(long+" You are not signed in.", false); !errors.Is(err, vault.ErrLocked) {
		t.Errorf("runError(late sign-in) = %v, want vault.ErrLocked", err)
	}
	if err := runError("session expired", true); err == nil || errors.Is(err, vault.ErrLocked) || err.Error() != "op failed: session expired." {
		t.Errorf("runError(service token) = %v, want non-locked op error", err)
	}
}
