package server

import (
	"reflect"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// The slash list says of a quick command what its entry says as it is written, every ${NAME} kept, while what it runs reads the variable
func TestQuickCommandsAreListedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent", Settings: []config.Setting{
		{Key: agentconfig.QuickCommands, Title: "Quick commands", About: "Commands of your own.", Default: map[string]any{}, Custom: true},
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
		t.Fatalf("the slash list says %v", helps)
	}
	// What runs reads the variable the command names
	raw, _ := cfg.Get(agentconfig.QuickCommands).(map[string]any)
	if kind, command, ok := quickEntry(raw, "status"); !ok || kind != agentconfig.QuickExec || command != "git -C a-repo-never-shown status" {
		t.Fatalf("the quick command runs %s %q", kind, command)
	}
	// A refusal of a kind that is neither says the kind as it is written
	t.Setenv("ICEBATH_TEST_KIND", "a-kind-never-shown")
	if err := cfg.Set(agentconfig.QuickCommands+".odd", map[string]any{"type": "${ICEBATH_TEST_KIND}", "command": "true"}); err != nil {
		t.Fatal(err)
	}
	written, _ := cfg.Written(agentconfig.QuickCommands).(map[string]any)
	shown, _ := written["odd"].(map[string]any)
	if help := quickHelp(shown, "a-kind-never-shown"); help != "Run true" {
		t.Fatalf("the slash list says %q", help)
	}
	if err := oddKind("/odd", shown); !strings.Contains(err.Error(), "“${ICEBATH_TEST_KIND}”") || strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("the refusal says %v", err)
	}
}
