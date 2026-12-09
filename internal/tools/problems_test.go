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

// The tools, toolsets and places of a host whose places' problems are found: the core of the web, files and commands every place but the
// webhooks comes with, a tool of direct messages whose check turns Telegram away, and a board tool that runs only in sessions of the board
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

// A tools host with the shelf in a folder of the test's own, and the settings of its default profile, which the places are set in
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

// Saves what the settings change of each place, every other place left as shipped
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

// Keys of the problems, in the order they are told
func placesKeys(problems []PlaceProblem) []string {
	keys := make([]string, len(problems))
	for i, problem := range problems {
		keys[i] = problem.Key
	}
	return keys
}

// The problem of the key, failing the test when there is none
func placesFound(t *testing.T, problems []PlaceProblem, key string) PlaceProblem {
	t.Helper()
	at := slices.IndexFunc(problems, func(p PlaceProblem) bool { return p.Key == key })
	if at < 0 {
		t.Fatalf("no problem %s among %v", key, placesKeys(problems))
	}
	return problems[at]
}

// Places as shipped, and places whose changes name what there is, have nothing wrong: populated places warn of nothing
func TestPlacesAsShippedHaveNoProblems(t *testing.T) {
	host, cfg := placesHost(t)
	if problems := host.PlaceProblems(cfg); len(problems) > 0 {
		t.Fatalf("the places as shipped have problems: %v", placesKeys(problems))
	}
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceBase: "core", toolsconfig.PlaceOn: []any{"chats", "all"}},
		"webhook": {toolsconfig.PlaceOff: []any{"terminal"}, toolsconfig.PlaceOn: []any{"file"}}})
	if problems := host.PlaceProblems(cfg); len(problems) > 0 {
		t.Fatalf("places changed to what there is have problems: %v", placesKeys(problems))
	}
	if said := host.Problems(cfg); len(said) > 0 {
		t.Fatalf("the check of the saved settings says %v", said)
	}
}

// A name a place starts from, turns on or turns off that is not a toolset or tool is said, with the one a user most likely meant: for the
// toolset it starts from, the one it comes with, as upstream's did-you-mean points at the platform's own bundle. A place left with no tool
// is said of it alone while other places have tools, and the check of the saved settings says each problem with what sets it right
func TestPlaceNamesThatAreNotAToolsetOrTool(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceBase: "icebath"},
		"telegram": {toolsconfig.PlaceOn: []any{"webb"}, toolsconfig.PlaceOff: []any{"ghost"}}})
	problems := host.PlaceProblems(cfg)
	want := []string{"unknown:cli:toolset:icebath", "empty:cli", "unknown:telegram:on:webb", "unknown:telegram:off:ghost"}
	if got := placesKeys(problems); !slices.Equal(got, want) {
		t.Fatalf("the problems are %v, want %v", got, want)
	}
	cases := []struct {
		key, said, fix string
	}{
		{"unknown:cli:toolset:icebath", "Command line is set to start from icebath, which is not a toolset or tool.",
			"Did you mean icebath-cli? Pick the toolset Command line starts from on the Tools screen, under Places, or put the place back as shipped."},
		{"empty:cli", "The agent has no tools in Command line.",
			"Turn toolsets on for Command line on the Tools screen, under Places, or put the place back as shipped."},
		{"unknown:telegram:on:webb", "webb is turned on for Telegram, but it is not a toolset or tool.",
			"Did you mean web? Take webb out of Turned on for Telegram, in Places under Tools in /settings, or put the place back as shipped on the " +
				"Tools screen."},
	}
	for _, c := range cases {
		problem := placesFound(t, problems, c.key)
		if problem.Said != c.said || problem.Fix != c.fix {
			t.Errorf("%s is said as %q with %q", c.key, problem.Said, problem.Fix)
		}
	}
	ghost := placesFound(t, problems, "unknown:telegram:off:ghost")
	if ghost.Said != "ghost is turned off for Telegram, but it is not a toolset or tool." || ghost.Name != "ghost" ||
		!strings.HasSuffix(ghost.Fix, "Take ghost out of Turned off for Telegram, in Places under Tools in /settings, or put the place back "+
			"as shipped on the Tools screen.") {
		t.Errorf("the name turned off is said as %q with %q", ghost.Said, ghost.Fix)
	}
	said := host.Problems(cfg)
	if len(said) != len(problems) {
		t.Fatalf("the check of the saved settings says %d problems, not %d", len(said), len(problems))
	}
	for i, problem := range problems {
		if said[i] != problem.Said+" "+problem.Fix {
			t.Errorf("the check of the saved settings says %q for %s", said[i], problem.Key)
		}
	}
}

// A toolset or tool a place starts from or turns on that can run elsewhere, but whose check turns the place away, is said as upstream says
// a toolset not available on a platform, and a place whose tools are all such is said to have none. One that can run nowhere is no problem
// of the place, and one turned on where its check takes the place is none either
func TestPlaceToolsNeverOfferedThere(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceOn: []any{"chats", "board"}},
		"telegram": {toolsconfig.PlaceBase: "chats"}, "webhook": {toolsconfig.PlaceOn: []any{"chats"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"unoffered:telegram:toolset:chats", "empty:telegram"}; !slices.Equal(got, want) {
		t.Fatalf("the problems are %v, want %v", got, want)
	}
	base := problems[0]
	if base.Said != "Telegram is set to start from chats, but none of its tools is offered there." || base.Fix != "Pick another toolset for "+
		"Telegram to start from on the Tools screen, under Places, or put the place back as shipped." {
		t.Errorf("the toolset never offered is said as %q with %q", base.Said, base.Fix)
	}
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOn: []any{"dm_send"}}})
	problems = host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"unoffered:telegram:on:dm_send"}; !slices.Equal(got, want) {
		t.Fatalf("the problems are %v, want %v", got, want)
	}
	if tool := problems[0]; tool.Said != "dm_send is turned on for Telegram, but the tool is never offered there." ||
		tool.Fix != "Turn dm_send off for Telegram on the Tools screen, under Places." {
		t.Errorf("the tool never offered is said as %q with %q", tool.Said, tool.Fix)
	}
}

// A name a place turns both on and off is said once, as off
func TestPlaceNameTurnedOnAndOff(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOn: []any{"web", "web"}, toolsconfig.PlaceOff: []any{"web"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"both:telegram:web"}; !slices.Equal(got, want) {
		t.Fatalf("the problems are %v, want %v", got, want)
	}
	if problems[0].Said != "web is turned both on and off for Telegram, so it stays off." || problems[0].Fix != "Take it out of Turned on "+
		"for Telegram, in Places under Tools in /settings, or out of Turned off there." {
		t.Errorf("the name turned on and off is said as %q with %q", problems[0].Said, problems[0].Fix)
	}
}

// When no place's sessions get a tool, that is said once for every place rather than once for each, as upstream's zero-valid-toolsets net
func TestNoPlaceGetsATool(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceOff: []any{"icebath-cli"}},
		"telegram": {toolsconfig.PlaceOff: []any{"core"}}, "webhook": {toolsconfig.PlaceOff: []any{"web"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"empty"}; !slices.Equal(got, want) {
		t.Fatalf("the problems are %v, want %v", got, want)
	}
	if problems[0].Said != "The agent has no tools in any place." || problems[0].Place.Surface != "" {
		t.Errorf("no tool anywhere is said as %q of %q", problems[0].Said, problems[0].Place.Surface)
	}
	said, err := host.Repair(cfg, problems[0])
	if err != nil || said != "Every place is back to the tools it comes with." {
		t.Fatalf("putting every place back says %q: %v", said, err)
	}
	if left := host.PlaceProblems(cfg); len(left) > 0 {
		t.Errorf("every place put back still has %v", placesKeys(left))
	}
}

// Each problem is set right in the place's settings alone, one at a time, saying what was done: a place goes back to the toolset it comes
// with, a name leaves the list that holds it, a place whose sessions get no tool is put back as shipped, and a place left with no change of
// its own leaves the settings
func TestPlaceProblemsRepaired(t *testing.T) {
	host, cfg := placesHost(t)
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceBase: "icebath"},
		"telegram": {toolsconfig.PlaceOn: []any{"webb", "dm_send"}, toolsconfig.PlaceOff: []any{"ghost"}},
		"webhook":  {toolsconfig.PlaceOn: []any{"web"}, toolsconfig.PlaceOff: []any{"web"}}})
	if got, want := placesKeys(host.PlaceProblems(cfg)), []string{"unknown:cli:toolset:icebath", "empty:cli", "unknown:telegram:on:webb",
		"unoffered:telegram:on:dm_send", "unknown:telegram:off:ghost", "both:webhook:web", "empty:webhook"}; !slices.Equal(got, want) {
		t.Fatalf("the problems are %v, want %v", got, want)
	}
	var said []string
	for range 10 {
		problems := host.PlaceProblems(cfg)
		if len(problems) == 0 {
			break
		}
		done, err := host.Repair(cfg, problems[0])
		if err != nil {
			t.Fatalf("repairing %s: %v", problems[0].Key, err)
		}
		said = append(said, done)
	}
	want := []string{"Command line starts from the toolset it comes with, icebath-cli.", "Took webb out of Turned on for Telegram.",
		"Took dm_send out of Turned on for Telegram.", "Took ghost out of Turned off for Telegram.",
		"Took web out of Turned on for Webhooks, so it stays off.", "Webhooks is back to the tools it comes with."}
	if !slices.Equal(said, want) {
		t.Fatalf("the repairs said %q, want %q", said, want)
	}
	if places, _ := cfg.Get(toolsconfig.Places).(map[string]any); len(places) > 0 {
		t.Errorf("places with no change of their own are kept in the settings: %v", places)
	}
	if _, err := host.Repair(cfg, PlaceProblem{}); err == nil {
		t.Error("a problem of no place was repaired")
	}
}
