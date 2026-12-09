package server

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// A key a provider's refusal may quote, and an address whose token only the scrub of what the jobs' files keep masks
var (
	quotedKey  = "ghp_" + strings.Repeat("Z", 36)
	signedHook = "https://hooks.example.com/deliver?token=opaque-token-456&state=keep"
)

// The failure the jobs' files keep has the key and the token of the address masked whatever the profile says, the rest of the address
// kept, and is cut to keptErrorChars (upstream cron/jobs_error_text.py sanitize_persisted_error)
func TestKeptErrorMasksAndBoundsTheFailure(t *testing.T) {
	cfg := config.New(t.TempDir())
	failure := "The provider refused the key " + quotedKey + " posting to " + signedHook + ". " + strings.Repeat("x", 3*keptErrorChars)
	kept := keptError(cfg, failure)
	for _, leaked := range []string{quotedKey, "opaque-token-456"} {
		if strings.Contains(kept, leaked) {
			t.Errorf("the kept failure carries %q: %s", leaked, kept)
		}
	}
	for _, said := range []string{"The provider refused the key", "token=***", "state=keep"} {
		if !strings.Contains(kept, said) {
			t.Errorf("the kept failure lacks %q: %s", said, kept)
		}
	}
	if n := utf8.RuneCountInString(kept); n != keptErrorChars {
		t.Errorf("the kept failure has %d characters rather than %d", n, keptErrorChars)
	}
	if got := keptError(cfg, ""); got != "" {
		t.Errorf("no failure was kept as %q", got)
	}
	short := "The provider limited the requests."
	if got := keptError(cfg, short); got != short {
		t.Errorf("a failure that holds nothing secret was kept as %q", got)
	}
}

// The incidents mask has the key masked whatever the profile says, and the values the vault filled for the profile too
func TestScrubbedMasksForTheProfile(t *testing.T) {
	cfg := config.New(t.TempDir()).In("cron-scrubbed")
	filledValue := "vault-filled-cron-value-8812"
	redact.Fill("cron-scrubbed", filledValue)
	t.Cleanup(func() { redact.Forget("cron-scrubbed") })
	got := scrubbed(cfg, "auth failed for "+quotedKey+" with "+filledValue, redact.Mode{Force: true})
	for _, leaked := range []string{quotedKey, filledValue} {
		if strings.Contains(got, leaked) {
			t.Errorf("the masked failure carries %q: %s", leaked, got)
		}
	}
	if !strings.HasPrefix(got, "auth failed for ") {
		t.Errorf("the masked failure lost its words: %s", got)
	}
}
