package server

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// Test credentials and signed URL for verifying persisted error redaction.
var (
	quotedKey  = "ghp_" + strings.Repeat("Z", 36)
	signedHook = "https://hooks.example.com/deliver?token=opaque-token-456&state=keep"
)

// TestKeptErrorMasksAndBoundsTheFailure verifies that keptError masks API keys and URL tokens and truncates to keptErrorChars.
func TestKeptErrorMasksAndBoundsTheFailure(t *testing.T) {
	cfg := config.New(t.TempDir())
	failure := "The provider refused the key " + quotedKey + " posting to " + signedHook + ". " + strings.Repeat("x", 3*keptErrorChars)
	kept := keptError(cfg, failure)
	for _, leaked := range []string{quotedKey, "opaque-token-456"} {
		if strings.Contains(kept, leaked) {
			t.Errorf("kept error still contains %q: %s", leaked, kept)
		}
	}
	for _, said := range []string{"The provider refused the key", "token=***", "state=keep"} {
		if !strings.Contains(kept, said) {
			t.Errorf("kept error missing %q: %s", said, kept)
		}
	}
	if n := utf8.RuneCountInString(kept); n != keptErrorChars {
		t.Errorf("kept error has %d characters, want %d", n, keptErrorChars)
	}
	if got := keptError(cfg, ""); got != "" {
		t.Errorf("keptError(\"\") = %q, want empty", got)
	}
	short := "The provider limited the requests."
	if got := keptError(cfg, short); got != short {
		t.Errorf("keptError(%q) = %q, want unchanged", short, got)
	}
}

// TestScrubbedMasksForTheProfile verifies that scrubbed masks API keys and vault-backed secrets.
func TestScrubbedMasksForTheProfile(t *testing.T) {
	cfg := config.New(t.TempDir()).In("cron-scrubbed")
	filledValue := "vault-filled-cron-value-8812"
	redact.Fill("cron-scrubbed", filledValue)
	t.Cleanup(func() { redact.Forget("cron-scrubbed") })
	got := scrubbed(cfg, "auth failed for "+quotedKey+" with "+filledValue, redact.Mode{Force: true})
	for _, leaked := range []string{quotedKey, filledValue} {
		if strings.Contains(got, leaked) {
			t.Errorf("scrubbed error still contains %q: %s", leaked, got)
		}
	}
	if !strings.HasPrefix(got, "auth failed for ") {
		t.Errorf("scrubbed error missing expected prefix: %s", got)
	}
}
