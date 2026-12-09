package tools

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

// The text a computer_use call types shows masked wherever the call is displayed: a key keeps only its head, a password the vault filled
// shows nowhere, plain text stays as written, the arguments of another action show as given, the arguments the call runs with are never
// changed, and the tool carries the rule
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
		t.Errorf("typed text shows as %v", shown)
	}
	if args["text"] != key+" then "+password {
		t.Errorf("the call's own arguments became %v", args)
	}
	if text := shownTyped(cfg, map[string]any{"action": "type", "text": "hello world"})["text"]; text != "hello world" {
		t.Errorf("plain text shows as %v", text)
	}
	click := map[string]any{"action": "click", "coordinate": []any{1.0, 2.0}}
	if got := shownTyped(cfg, click); got["action"] != "click" || len(got) != 2 {
		t.Errorf("a click shows as %v", got)
	}
	for _, def := range (&registrant{}).Tools() {
		if shown := def.ShownArguments(cfg, `{"action": "type", "text": "`+key+`"}`); def.Shown == nil || strings.Contains(shown, key) {
			t.Errorf("%s shows %s", def.Name, shown)
		}
	}
}
