package prompt

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// A session of a chat app is told what the app says of writing there, as the profile has the app set up, with the person's own
// changes to it as to the advice of any other app
func TestChatAppsSayHowToWriteThere(t *testing.T) {
	cfg := config.New(t.TempDir())
	const name = agentconfig.PromptKey + ".test_name"
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent"}, {Key: agentconfig.PromptKey, Parent: agentconfig.Key, Title: "Prompt", Settings: []config.Setting{
		{Key: agentconfig.PlatformHints, Title: "Advice by app", About: "Changes to the advice.", Default: map[string]any{}},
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
	told := func(app string) string { return platformHint(&prompt.Env{Config: cfg, Platform: app}, apps) }
	if got := told("Pigeon "); got != "You write on paper tied to a pigeon." {
		t.Errorf("a session of the app is told %q", got)
	}
	if got := told("lantern"); got != "You signal as nobody." {
		t.Errorf("a session of an app whose advice follows the settings is told %q", got)
	}
	if got := told("tui"); !strings.Contains(got, "terminal UI") {
		t.Errorf("a session of the terminal app is told %q", got)
	}
	if got := told("semaphore"); got != "" {
		t.Errorf("a session of an app nothing knows is told %q", got)
	}
	if got := platformHint(&prompt.Env{Config: cfg, Platform: "pigeon"}, nil); got != "" {
		t.Errorf("without chat apps a session is told %q", got)
	}
	if err := cfg.Set(agentconfig.PlatformHints, map[string]any{"pigeon": "Keep it light.", "lantern": map[string]any{"replace": "Blink twice."}}); err != nil {
		t.Fatal(err)
	}
	if got := told("pigeon"); got != "You write on paper tied to a pigeon.\n\nKeep it light." {
		t.Errorf("with an addition a session is told %q", got)
	}
	if got := told("lantern"); got != "Blink twice." {
		t.Errorf("with a replacement a session is told %q", got)
	}
}
