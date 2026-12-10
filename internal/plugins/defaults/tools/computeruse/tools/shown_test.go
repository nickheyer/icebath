package tools

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// TestShownTypedMasksTheTypedText verifies that shownTyped redacts secrets and tokens in typed text without mutating the original args.
func TestShownTypedMasksTheTypedText(t *testing.T) {
	cfg := config.New(t.TempDir())
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	const password = "Hunter2Correct!"
	redact.Fill(cfg.Profile(), password)
	t.Cleanup(func() { redact.Forget(cfg.Profile()) })
	key := "ghp_ABCDEFGHIJ1234567890"
	args := map[string]any{"action": "type", "text": key + " then " + password}
	shown := shownTyped(cfg, args)
	if text, _ := shown["text"].(string); strings.Contains(text, key) || strings.Contains(text, password) || shown["action"] != "type" {
		t.Errorf("shownTyped() = %v, want redacted text", shown)
	}
	if args["text"] != key+" then "+password {
		t.Errorf("input args mutated to %v", args)
	}
	if text := shownTyped(cfg, map[string]any{"action": "type", "text": "hello world"})["text"]; text != "hello world" {
		t.Errorf("plain text = %v, want %q", text, "hello world")
	}
	click := map[string]any{"action": "click", "coordinate": []any{1.0, 2.0}}
	if got := shownTyped(cfg, click); got["action"] != "click" || len(got) != 2 {
		t.Errorf("click args = %v, want unchanged", got)
	}
	for _, def := range (&registrant{}).Tools() {
		if shown := def.ShownArguments(cfg, `{"action": "type", "text": "`+key+`"}`); def.Shown == nil || strings.Contains(shown, key) {
			t.Errorf("%s.ShownArguments() leaked secret: %s", def.Name, shown)
		}
	}
}
