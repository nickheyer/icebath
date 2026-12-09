package vault

import (
	"errors"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/vault"
)

// TestErrorsQuoteTheStartOfTheTextOpWrites checks the failed unlock and the failed call against the upstream 1Password vault backend:
// each quotes the first 200 characters of the scrubbed error text, a session or sign-in word anywhere in it means a locked vault unless
// a service account token signs op in, and an unlock with no error text gets a fixed sentence.
func TestErrorsQuoteTheStartOfTheTextOpWrites(t *testing.T) {
	long := strings.Repeat("e", 199) + "xy"
	for text, want := range map[string]string{
		"":                                      "1Password did not unlock: op did not return a session token.",
		"\x1b[31m[ERROR]\x1b[0m bad password\n": "1Password did not unlock: [ERROR] bad password.",
		" \x1c" + long:                          "1Password did not unlock: " + strings.Repeat("e", 199) + "x.",
	} {
		if err := unlockError(text); err == nil || err.Error() != want {
			t.Errorf("%q gives %v, want %q", text, err, want)
		}
	}
	if err := runError("\x1b[1m"+long+"\x1b[0m", false); err == nil || err.Error() != "op stopped with an error: "+strings.Repeat("e", 199)+"x." {
		t.Errorf("a long error gives %v", err)
	}
	if err := runError(long+" You are not signed in.", false); !errors.Is(err, vault.ErrLocked) {
		t.Errorf("a sign-in failure named past the quoted text gives %v, want the locked vault error", err)
	}
	if err := runError("session expired", true); err == nil || errors.Is(err, vault.ErrLocked) || err.Error() != "op stopped with an error: session expired." {
		t.Errorf("a service account failure gives %v, want op's own error", err)
	}
}
