package server

import (
	"reflect"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// Verify Quicks lists unexpanded ${NAME} placeholders while quickEntry expands them.
func TestQuickCommandsAreListedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent", Settings: []config.Setting{
		{Key: agentconfig.QuickCommands, Title: "Quick commands", About: "Custom slash commands.", Default: map[string]any{}, Custom: true},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_REPO", "a-repo-never-shown")
	if err := cfg.Set(agentconfig.QuickCommands, map[string]any{
		"status": map[string]any{"command": "git -C ${ICEBATH_TEST_REPO} status"},
		"jump":   map[string]any{"type": agentconfig.QuickAlias, "command": "/model ${ICEBATH_TEST_REPO}"},
		"told":   map[string]any{"command": "true", "description": "Look at ${ICEBATH_TEST_REPO}"},
	}); err != nil {
		t.Fatal(err)
	}
	helps := map[string]string{}
	for _, command := range (&Agent{}).Quicks(cfg) {
		helps[command.Name] = command.Help
	}
	want := map[string]string{"status": "Run git -C ${ICEBATH_TEST_REPO} status", "jump": "Same as /model ${ICEBATH_TEST_REPO}",
		"told": "Look at ${ICEBATH_TEST_REPO}"}
	if !reflect.DeepEqual(helps, want) {
		t.Fatalf("helps = %v, want %v", helps, want)
	}
	// quickEntry returns expanded values.
	raw, _ := cfg.Get(agentconfig.QuickCommands).(map[string]any)
	if kind, command, ok := quickEntry(raw, "status"); !ok || kind != agentconfig.QuickExec || command != "git -C a-repo-never-shown status" {
		t.Fatalf("quickEntry = (%s, %q, %v)", kind, command, ok)
	}
	// oddKind preserves unexpanded ${NAME} values.
	t.Setenv("ICEBATH_TEST_KIND", "a-kind-never-shown")
	if err := cfg.Set(agentconfig.QuickCommands+".odd", map[string]any{"type": "${ICEBATH_TEST_KIND}", "command": "true"}); err != nil {
		t.Fatal(err)
	}
	written, _ := cfg.Written(agentconfig.QuickCommands).(map[string]any)
	shown, _ := written["odd"].(map[string]any)
	if help := quickHelp(shown, "a-kind-never-shown"); help != "Run true" {
		t.Fatalf("quickHelp = %q, want %q", help, "Run true")
	}
	if err := oddKind("/odd", shown); !strings.Contains(err.Error(), "“${ICEBATH_TEST_KIND}”") || strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("oddKind = %v", err)
	}
}
