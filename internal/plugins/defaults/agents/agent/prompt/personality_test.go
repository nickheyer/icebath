package prompt

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// A personality of the person's own is listed as it is written, every ${NAME} kept, while what the agent is told reads the variable
func TestPersonalitiesAreListedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent"}, {Key: agentconfig.PromptKey, Parent: agentconfig.Key, Title: "Prompt",
		Settings: []config.Setting{
			{Key: agentconfig.Personalities, Title: "Your personalities", About: "Personalities of your own.", Default: map[string]any{}, Custom: true},
		}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_MOOD", "a-mood-never-shown")
	if err := cfg.Set(agentconfig.Personalities, map[string]any{
		"calm":   map[string]any{"system_prompt": "Be ${ICEBATH_TEST_MOOD}.", "tone": "soft"},
		"brief":  map[string]any{"description": "Brief and ${ICEBATH_TEST_MOOD}", "system_prompt": "Be brief."},
		"pirate": "Talk ${ICEBATH_TEST_MOOD}.",
	}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][2]string{
		"calm":   {"Be ${ICEBATH_TEST_MOOD}.", "Be a-mood-never-shown.\nTone: soft"},
		"brief":  {"Brief and ${ICEBATH_TEST_MOOD}", "Be brief."},
		"pirate": {"Talk ${ICEBATH_TEST_MOOD}.", "Talk a-mood-never-shown."},
	} {
		found, ok := Find(cfg, name)
		if !ok {
			t.Fatalf("there is no personality %s", name)
		}
		if about := found.About(); about != want[0] {
			t.Errorf("%s is listed as %q", name, about)
		}
		if told := found.Instructions(); told != want[1] {
			t.Errorf("%s tells the agent %q", name, told)
		}
	}
	// The choices of the personality setting say the same, and a built in one keeps its own line
	for _, option := range Options(cfg)() {
		if strings.Contains(option.About, "never-shown") {
			t.Errorf("the choice %s says %q", option.Value, option.About)
		}
		if option.Value == "helpful" && option.About != "Friendly and helpful" {
			t.Errorf("the built in choice says %q", option.About)
		}
	}
}
