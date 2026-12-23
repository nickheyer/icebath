package server

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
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
	for _, command := range newTestAgent(t, nil, nil).Quicks(cfg) {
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

// A command the chat app did not admit by name, such as the target of a quick command or what a hook rewrote the typed command into,
// runs for a sender whose commands are limited only when that sender holds it.
func TestAnIndirectCommandNeedsTheSendersOwnPermission(t *testing.T) {
	ran := 0
	counted := func(context.Context, *slash.Call) (string, error) {
		ran++
		return "done", nil
	}
	a, r := newTestAgent(t, nil, nil), &run{}
	powerful := slash.Command{Name: "model", Aliases: []string{"m"}, Run: counted}
	limited := &slash.Call{Commands: []string{"jump"}}
	if _, err := a.commanded(context.Background(), r, powerful, limited, true); err == nil || ran != 0 ||
		!strings.Contains(err.Error(), "Only command admins can run /model here.") {
		t.Fatalf("a limited sender reached /model through a quick command: err=%v ran=%d", err, ran)
	}
	// The command the chat app admitted by name runs as before, and so does one the sender holds, by name or alias.
	if _, err := a.commanded(context.Background(), r, powerful, limited, false); err != nil || ran != 1 {
		t.Fatalf("the command the chat app admitted did not run: err=%v ran=%d", err, ran)
	}
	for _, held := range [][]string{{"model"}, {"m"}} {
		if _, err := a.commanded(context.Background(), r, powerful, &slash.Call{Commands: held}, true); err != nil {
			t.Fatalf("a sender holding %v was refused /model: %v", held, err)
		}
	}
	// A sender with no limits runs everything, and every admitted sender runs the commands no restriction takes away.
	if _, err := a.commanded(context.Background(), r, powerful, &slash.Call{}, true); err != nil {
		t.Fatalf("an unrestricted sender was refused: %v", err)
	}
	if _, err := a.commanded(context.Background(), r, slash.Command{Name: "help", Run: counted}, limited, true); err != nil {
		t.Fatalf("a limited sender was refused /help: %v", err)
	}
	if ran != 5 {
		t.Fatalf("%d commands ran, want 5", ran)
	}
}
