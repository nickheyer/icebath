package server

import (
	"os"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// What a subagent wrote reaches the parent with its key masked while the profile masks secrets, kept when the profile turned masking
// off, and masked on disk whatever the profile says. The values the vault filled for the profile are masked every time (upstream
// agent/subagents/redaction.py redact_child_text)
func TestChildTextMasksAsTheProfileSays(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := os.MkdirAll(cfg.ProfileDir("childtext"), 0o700); err != nil {
		t.Fatal(err)
	}
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("childtext"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	filledValue := "vault-filled-child-value-5521"
	redact.Fill("childtext", filledValue)
	t.Cleanup(func() { redact.Forget("childtext") })
	key := "ghp_" + strings.Repeat("Z", 36)
	text := "The child used " + key + " and typed " + filledValue + " into the page."
	check := func(name, got string, keyKept bool) {
		t.Helper()
		if strings.Contains(got, filledValue) {
			t.Errorf("%s: the value the vault filled reached the parent: %q", name, got)
		}
		if strings.Contains(got, key) != keyKept {
			t.Errorf("%s: the parent reads %q", name, got)
		}
		if !strings.HasPrefix(got, "The child used ") || !strings.HasSuffix(got, " into the page.") {
			t.Errorf("%s: the words around the secrets were lost: %q", name, got)
		}
	}
	check("masking on", childText(cfg, text, false), false)
	check("masking on, kept on disk", childText(cfg, text, true), false)
	if err := cfg.Set(toolsconfig.RedactSecrets, false); err != nil {
		t.Fatal(err)
	}
	check("masking off", childText(cfg, text, false), true)
	check("masking off, kept on disk", childText(cfg, text, true), false)
	if got := childText(cfg, "", true); got != "" {
		t.Errorf("no text reached the parent as %q", got)
	}
}
