package tools

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// placesShelf registers test tools, toolsets, and surface bundles for PlaceProblems tests.
type placesShelf struct{}

func (placesShelf) Tools() []Def {
	run := func(context.Context, *Call) string { return "" }
	def := func(name, toolset string, check func(*Env) bool) Def {
		return Def{Name: name, Toolset: toolset, Schema: Schema("Does "+name, nil, nil), Handler: run, Check: check}
	}
	return []Def{def("web_search", "web", nil), def("read_file", "file", nil), def("terminal", "terminal", nil),
		def("dm_send", "chats", func(env *Env) bool { return env.Platform != "telegram" }),
		def("board_show", "board", func(env *Env) bool { return env.Platform == "board" })}
}

func (placesShelf) Toolsets() []Toolset {
	return []Toolset{{Name: "core", Members: []string{"web", "file", "terminal"}}, {Name: "icebath-cli", Members: []string{"core"}}}
}

func (placesShelf) Bundles() []Bundle {
	return []Bundle{{Title: "Every other place", Toolset: "icebath-cli"}, {Surface: "cli", Title: "Command line", Toolset: "icebath-cli"},
		{Surface: "telegram", Title: "Telegram", Toolset: "icebath-cli"}, {Surface: "webhook", Title: "Webhooks", Toolset: "web"}}
}

// placesHost creates an isolated Tools host and default profile config with placesShelf registered.
func placesHost(t *testing.T) (*Tools, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := New(cfg, hooks.New(cfg))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	host.Register(placesShelf{})
	return host, cfg.In("default")
}

// placesSaved writes per-surface tool overrides to config.
func placesSaved(t *testing.T, cfg *config.Config, places map[string]map[string]any) {
	t.Helper()
	table := map[string]any{}
	for surface, entry := range places {
		table[surface] = entry
	}
	if err := cfg.Set(toolsconfig.Places, table); err != nil {
		t.Fatal(err)
	}
}

// placesKeys returns problem keys in order.
func placesKeys(problems []PlaceProblem) []string {
	keys := make([]string, len(problems))
	for i, problem := range problems {
		keys[i] = problem.Key
	}
	return keys
}

// placesFound returns the PlaceProblem matching key or fails the test.
func placesFound(t *testing.T, problems []PlaceProblem, key string) PlaceProblem {
	t.Helper()
	at := slices.IndexFunc(problems, func(p PlaceProblem) bool { return p.Key == key })
	if at < 0 {
		t.Fatalf("missing problem %s among %v", key, placesKeys(problems))
	}
	return problems[at]
}

// TestPlacesAsShippedHaveNoProblems verifies that default bundles and valid overrides report no problems.
func TestPlacesAsShippedHaveNoProblems(t *testing.T) {
	host, cfg := placesHost(t)
	if problems := host.PlaceProblems(cfg); len(problems) > 0 {
		t.Fatalf("default places reported problems: %v", placesKeys(problems))
	}
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceBase: "core", toolsconfig.PlaceOn: []any{"chats", "all"}},
		"webhook": {toolsconfig.PlaceOff: []any{"terminal"}, toolsconfig.PlaceOn: []any{"file"}}})
	if problems := host.PlaceProblems(cfg); len(problems) > 0 {
		t.Fatalf("valid overrides reported problems: %v", placesKeys(problems))
	}
	if said := host.Problems(cfg); len(said) > 0 {
		t.Fatalf("Problems() = %v, want empty", said)
	}
}

// TestPlaceNamesThatAreNotAToolsetOrTool verifies unknown base/on/off errors, close-match suggestions,
// empty-place reporting, and Problems() formatting.
func TestPlaceNamesThatAreNotAToolsetOrTool(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceBase: "icebath"},
		"telegram": {toolsconfig.PlaceOn: []any{"webb"}, toolsconfig.PlaceOff: []any{"ghost"}}})
	problems := host.PlaceProblems(cfg)
	want := []string{"unknown:cli:toolset:icebath", "empty:cli", "unknown:telegram:on:webb", "unknown:telegram:off:ghost"}
	if got := placesKeys(problems); !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	cases := []struct {
		key, said, fix string
	}{
		{"unknown:cli:toolset:icebath", "Command line uses base toolset icebath, which is not a known toolset or tool.",
			"Did you mean icebath-cli? Choose a valid base toolset for Command line on the Tools screen under Places, or reset it to defaults."},
		{"empty:cli", "No tools are available in Command line.",
			"Enable toolsets for Command line on the Tools screen under Places, or reset it to defaults."},
		{"unknown:telegram:on:webb", "webb is enabled for Telegram, but it is not a known toolset or tool.",
			"Did you mean web? Remove webb from Turned on for Telegram, in Places under Tools in /settings, or reset the place to defaults on the " +
				"Tools screen."},
	}
	for _, c := range cases {
		problem := placesFound(t, problems, c.key)
		if problem.Said != c.said || problem.Fix != c.fix {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.key, problem.Said, problem.Fix, c.said, c.fix)
		}
	}
	ghost := placesFound(t, problems, "unknown:telegram:off:ghost")
	if ghost.Said != "ghost is disabled for Telegram, but it is not a known toolset or tool." || ghost.Name != "ghost" ||
		!strings.HasSuffix(ghost.Fix, "Remove ghost from Turned off for Telegram, in Places under Tools in /settings, or reset the place to "+
			"defaults on the Tools screen.") {
		t.Errorf("unknown disabled entry: got (%q, %q)", ghost.Said, ghost.Fix)
	}
	said := host.Problems(cfg)
	if len(said) != len(problems) {
		t.Fatalf("Problems() count = %d, want %d", len(said), len(problems))
	}
	for i, problem := range problems {
		if said[i] != problem.Said+" "+problem.Fix {
			t.Errorf("Problems()[%d] = %q, want %q", i, said[i], problem.Said+" "+problem.Fix)
		}
	}
}

// TestPlaceToolsNeverOfferedThere verifies reporting when an enabled toolset or tool is runnable elsewhere
// but blocked by surface checks.
func TestPlaceToolsNeverOfferedThere(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceOn: []any{"chats", "board"}},
		"telegram": {toolsconfig.PlaceBase: "chats"}, "webhook": {toolsconfig.PlaceOn: []any{"chats"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"unoffered:telegram:toolset:chats", "empty:telegram"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	base := problems[0]
	if base.Said != "Telegram uses base toolset chats, but none of its tools are available there." || base.Fix != "Choose another base toolset for "+
		"Telegram on the Tools screen under Places, or reset it to defaults." {
		t.Errorf("unoffered base: got (%q, %q)", base.Said, base.Fix)
	}
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOn: []any{"dm_send"}}})
	problems = host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"unoffered:telegram:on:dm_send"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if tool := problems[0]; tool.Said != "dm_send is enabled for Telegram, but that tool is never available there." ||
		tool.Fix != "Disable dm_send for Telegram on the Tools screen under Places." {
		t.Errorf("unoffered tool: got (%q, %q)", tool.Said, tool.Fix)
	}
}

// TestPlaceNameTurnedOnAndOff verifies reporting when the same name appears in both on and off lists.
func TestPlaceNameTurnedOnAndOff(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOn: []any{"web", "web"}, toolsconfig.PlaceOff: []any{"web"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"both:telegram:web"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if problems[0].Said != "web is both enabled and disabled for Telegram, so it remains disabled." || problems[0].Fix != "Remove it from Turned on "+
		"for Telegram, in Places under Tools in /settings or from Turned off." {
		t.Errorf("conflicting entry: got (%q, %q)", problems[0].Said, problems[0].Fix)
	}
}

// TestNoPlaceGetsATool verifies that when all places lack tools, a single global problem is emitted and repaired.
func TestNoPlaceGetsATool(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceOff: []any{"icebath-cli"}},
		"telegram": {toolsconfig.PlaceOff: []any{"core"}}, "webhook": {toolsconfig.PlaceOff: []any{"web"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"empty"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if problems[0].Said != "No tools are enabled in any place." || problems[0].Place.Surface != "" {
		t.Errorf("global empty problem: got (%q, surface=%q)", problems[0].Said, problems[0].Place.Surface)
	}
	said, err := host.Repair(cfg, problems[0])
	if err != nil || said != "Reset all places to their default toolsets." {
		t.Fatalf("Repair() = (%q, %v)", said, err)
	}
	if left := host.PlaceProblems(cfg); len(left) > 0 {
		t.Errorf("remaining problems after reset: %v", placesKeys(left))
	}
}

// TestPlaceProblemsRepaired verifies step-by-step repair of invalid base, on, off, conflicting, and empty problems,
// and ensures empty surface overrides are pruned from config.
func TestPlaceProblemsRepaired(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceBase: "icebath"},
		"telegram": {toolsconfig.PlaceOn: []any{"webb", "dm_send"}, toolsconfig.PlaceOff: []any{"ghost"}},
		"webhook":  {toolsconfig.PlaceOn: []any{"web"}, toolsconfig.PlaceOff: []any{"web"}}})
	if got, want := placesKeys(host.PlaceProblems(cfg)), []string{"unknown:cli:toolset:icebath", "empty:cli", "unknown:telegram:on:webb",
		"unoffered:telegram:on:dm_send", "unknown:telegram:off:ghost", "both:webhook:web", "empty:webhook"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	var said []string
	for range 10 {
		problems := host.PlaceProblems(cfg)
		if len(problems) == 0 {
			break
		}
		done, err := host.Repair(cfg, problems[0])
		if err != nil {
			t.Fatalf("Repair(%s): %v", problems[0].Key, err)
		}
		said = append(said, done)
	}
	want := []string{"Command line now uses its default toolset, icebath-cli.", "Removed webb from Turned on for Telegram.",
		"Removed dm_send from Turned on for Telegram.", "Removed ghost from Turned off for Telegram.",
		"Removed web from Turned on for Webhooks, leaving it disabled.", "Reset Webhooks to its default toolsets."}
	if !slices.Equal(said, want) {
		t.Fatalf("repairs = %q, want %q", said, want)
	}
	if places, _ := cfg.Get(toolsconfig.Places).(map[string]any); len(places) > 0 {
		t.Errorf("empty surface overrides remained in config: %v", places)
	}
	if _, err := host.Repair(cfg, PlaceProblem{}); err == nil {
		t.Error("expected error when repairing empty PlaceProblem")
	}
}
