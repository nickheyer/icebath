package prompt

import (
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Verifies gateway platform hints respect dynamic config values and user replace/append overrides.
func TestChatAppsSayHowToWriteThere(t *testing.T) {
	cfg := config.New(t.TempDir())
	const name = agentconfig.PromptKey + ".test_name"
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent"}, {Key: agentconfig.PromptKey, Parent: agentconfig.Key, Title: "Prompt", Settings: []config.Setting{
		{Key: agentconfig.PlatformHints, Title: "Platform hints", About: "Platform hint overrides.", Default: map[string]any{}},
		{Key: name, Title: "Name", About: "A name.", Default: "nobody"},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	apps := new(gateway.Registry)
	apps.Register(gateway.Platform{Name: "pigeon", Title: "Pigeon", Hint: "You write on paper tied to a pigeon."})
	apps.Register(gateway.Platform{Name: "lantern", Title: "Lantern", Hint: "never told",
		HintOf: func(cfg *config.Config) string { return "You signal as " + cfg.GetString(name) + "." }})
	told := func(app string) string { return PlatformHint(&prompt.Env{Config: cfg, Platform: app}, apps) }
	if got := told("Pigeon "); got != "You write on paper tied to a pigeon." {
		t.Errorf("pigeon hint = %q", got)
	}
	if got := told("lantern"); got != "You signal as nobody." {
		t.Errorf("lantern hint = %q", got)
	}
	if got := told("tui"); !strings.Contains(got, "terminal client") {
		t.Errorf("tui hint = %q", got)
	}
	if got := told("semaphore"); got != "" {
		t.Errorf("unknown platform hint = %q, want empty", got)
	}
	if got := PlatformHint(&prompt.Env{Config: cfg, Platform: "pigeon"}, nil); got != "" {
		t.Errorf("pigeon hint with nil registry = %q, want empty", got)
	}
	if err := cfg.Set(agentconfig.PlatformHints, map[string]any{"pigeon": "Keep it light.", "lantern": map[string]any{"replace": "Blink twice."}}); err != nil {
		t.Fatal(err)
	}
	if got := told("pigeon"); got != "You write on paper tied to a pigeon.\n\nKeep it light." {
		t.Errorf("pigeon hint with append = %q", got)
	}
	if got := told("lantern"); got != "Blink twice." {
		t.Errorf("lantern hint with replace = %q", got)
	}
}

// Verifies each built-in surface has its own hint and other surfaces get an empty hint.
func TestBuiltInSurfacesHaveHints(t *testing.T) {
	for surface, says := range map[string]string{"cron": "scheduled cron job", "cli": "command-line client", "tui": "terminal client",
		"local": "did not say what kind", "acp": "Agent Client Protocol", "api_server": "through an API server"} {
		if hint, ok := surfaceHint(surface); !ok || !strings.Contains(hint, says) {
			t.Errorf("surfaceHint(%q) = %q, %v, want a hint containing %q", surface, hint, ok, says)
		}
		if hint := PlatformHint(&prompt.Env{Platform: " " + strings.ToUpper(surface) + " "}, nil); !strings.Contains(hint, says) {
			t.Errorf("PlatformHint without a config for %q = %q, want a hint containing %q", surface, hint, says)
		}
	}
	for _, surface := range []string{"", "pigeon", "CLI"} {
		if hint, ok := surfaceHint(surface); ok || hint != "" {
			t.Errorf("surfaceHint(%q) = %q, %v, want \"\", false", surface, hint, ok)
		}
	}
}
