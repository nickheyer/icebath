package tools

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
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
	return []Bundle{{Title: "Every other place", Toolset: "icebath-cli"}, {Surface: "cli", Title: "Shell sessions", Toolset: "icebath-cli"},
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
		{"unknown:cli:toolset:icebath", "Shell sessions uses base toolset icebath, which is not a known toolset or tool.",
			"Did you mean icebath-cli? Choose a valid base toolset for Shell sessions with /tools place cli base <toolset>, or reset it to " +
				"defaults."},
		{"empty:cli", "No tools are available in Shell sessions.",
			"Enable toolsets for Shell sessions with /tools place cli enable <toolset>, or reset it to defaults."},
		{"unknown:telegram:on:webb", "webb is enabled for Telegram, but it is not a known toolset or tool.",
			"Did you mean web? Remove webb from Turned on for Telegram, in Places under Tools in /settings, or reset the place to defaults " +
				"with /tools place telegram reset."},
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
			"defaults with /tools place telegram reset.") {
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
		"Telegram with /tools place telegram base <toolset>, or reset it to defaults." {
		t.Errorf("unoffered base: got (%q, %q)", base.Said, base.Fix)
	}
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOn: []any{"dm_send"}}})
	problems = host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"unoffered:telegram:on:dm_send"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if tool := problems[0]; tool.Said != "dm_send is enabled for Telegram, but that tool is never available there." ||
		tool.Fix != "Disable dm_send for Telegram with /tools place telegram disable dm_send." {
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

// awayShelf stands for an MCP server called notes that is configured but not connected: its toolset and tools are listed only while it
// runs, so it tells (Absentee) that their names may be its.
type awayShelf struct{}

func (awayShelf) Tools() []Def { return nil }

func (awayShelf) Absent(_ *config.Config, name string, sets bool) bool {
	return sets && name == "mcp-notes" || strings.HasPrefix(name, "mcp__notes__")
}

func (awayShelf) Asleep(*config.Config) ([]string, bool) { return []string{"mcp-notes"}, false }

// TestPlacesNamingAServerThatIsAwayAreNotWidened verifies that /doctor fix never turns tools on in a place because a toolset or tool it
// names belongs to a server that is configured but not running: Telegram based on that server's toolset keeps that base and is not reset
// while it has no tools, a tool of it the place turns off stays off, a place left with no tools that turns on such a tool is not reset,
// and when every place has no tools for that reason the places are not reset all at once. A name nothing configured could provide is a
// mistake, and is repaired in the same places as the owner's repairs do it.
func TestPlacesNamingAServerThatIsAwayAreNotWidened(t *testing.T) {
	host, cfg := placesHost(t)
	host.Register(awayShelf{})
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "mcp-notes", toolsconfig.PlaceOff: []any{"mcp__notes__delete"}}})
	problems := host.PlaceProblems(cfg)
	if got, want := placesKeys(problems), []string{"unknown:telegram:toolset:mcp-notes", "unknown:telegram:off:mcp__notes__delete",
		"empty:telegram"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	for _, problem := range problems {
		if problem.Repairable() {
			t.Errorf("%s is repairable, want it left to the person", problem.Key)
		}
		if done, err := host.Repair(cfg, problem); err == nil {
			t.Errorf("Repair(%s) = %q, want it refused", problem.Key, done)
		}
	}
	if base := placesFound(t, problems, "unknown:telegram:toolset:mcp-notes"); !strings.Contains(base.Fix, "It may be the toolset of an MCP "+
		"server or an extension that is not running, which Telegram uses when it runs. If not, choose a valid base toolset") {
		t.Errorf("fix for the base toolset of a server that is away = %q", base.Fix)
	}
	if base := cfg.GetString(toolsconfig.Places + ".telegram." + toolsconfig.PlaceBase); base != "mcp-notes" ||
		!slices.Equal(cfg.GetStringSlice(toolsconfig.Places+".telegram."+toolsconfig.PlaceOff), []string{"mcp__notes__delete"}) {
		t.Errorf("Telegram after the refused repairs: base %q, turned off %v, want mcp-notes and [mcp__notes__delete]", base,
			cfg.GetStringSlice(toolsconfig.Places+".telegram."+toolsconfig.PlaceOff))
	}
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOff: []any{"icebath-cli"},
		toolsconfig.PlaceOn: []any{"mcp__notes__read"}}})
	empty := placesFound(t, host.PlaceProblems(cfg), "empty:telegram")
	if empty.Repairable() || !strings.HasPrefix(empty.Fix, "It may get tools from an MCP server or an extension that is not running") {
		t.Errorf("empty:telegram turning on an away tool: repairable %t, fix %q", empty.Repairable(), empty.Fix)
	}
	if done, err := host.Repair(cfg, empty); err == nil {
		t.Errorf("Repair(empty:telegram) = %q, want it refused", done)
	}
	placesSaved(t, cfg, map[string]map[string]any{"cli": {toolsconfig.PlaceOff: []any{"icebath-cli"}},
		"telegram": {toolsconfig.PlaceBase: "mcp-notes"}, "webhook": {toolsconfig.PlaceOff: []any{"web"}}})
	every := placesFound(t, host.PlaceProblems(cfg), "empty")
	if every.Repairable() {
		t.Error("every place empty while Telegram is based on an away toolset is repairable, want it left to the person")
	}
	if done, err := host.Repair(cfg, every); err == nil {
		t.Errorf("Repair(empty) = %q, want it refused", done)
	}
	if base := cfg.GetString(toolsconfig.Places + ".telegram." + toolsconfig.PlaceBase); base != "mcp-notes" {
		t.Errorf("Telegram's base toolset after the refused reset = %q, want mcp-notes", base)
	}
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOff: []any{"icebath-cli"}}})
	if known := placesFound(t, host.PlaceProblems(cfg), "empty:telegram"); !known.Repairable() {
		t.Error("empty:telegram with every name known is not repairable, want /doctor fix to reset it")
	}
	// Names no configured server or installed extension could provide are mistakes, repaired as the owner's repairs do.
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "mcp-notez", toolsconfig.PlaceOff: []any{"ghost"}}})
	typos := host.PlaceProblems(cfg)
	if got, want := placesKeys(typos), []string{"unknown:telegram:toolset:mcp-notez", "unknown:telegram:off:ghost", "empty:telegram"}; !slices.Equal(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	for _, problem := range typos {
		if !problem.Repairable() {
			t.Errorf("%s, a name nothing configured could provide, is not repairable", problem.Key)
		}
	}
	if done, err := host.Repair(cfg, typos[0]); err != nil || done != "Telegram now uses its default toolset, icebath-cli." {
		t.Errorf("Repair(%s) = %q, %v, want the default toolset back", typos[0].Key, done, err)
	}
	if done, err := host.Repair(cfg, placesFound(t, host.PlaceProblems(cfg), "unknown:telegram:off:ghost")); err != nil ||
		done != "Removed ghost from Turned off for Telegram." {
		t.Errorf("Repair(unknown:telegram:off:ghost) = %q, %v, want ghost removed", done, err)
	}
}

// blindShelf stands for an extension that runs code, granted chat apps, which is stopped and has not run since it was installed: any name
// may be one of its tools or toolsets, or the place of its chat app, once it runs, and the toolsets it registers then cannot be named.
type blindShelf struct{}

func (blindShelf) Tools() []Def { return nil }

func (blindShelf) Absent(_ *config.Config, name string, _ bool) bool { return name != "" }

func (blindShelf) Asleep(*config.Config) ([]string, bool) { return nil, true }

func (blindShelf) PlaceAbsent(_ *config.Config, name string) bool { return name != "" }

// chatShelf stands for a stopped extension that registered the chat app chatapp when it last ran.
type chatShelf struct{}

func (chatShelf) Tools() []Def { return nil }

func (chatShelf) Absent(*config.Config, string, bool) bool { return false }

func (chatShelf) Asleep(*config.Config) ([]string, bool) { return nil, false }

func (chatShelf) PlaceAbsent(_ *config.Config, name string) bool { return name == "chatapp" }

// openShelf adds a place that takes in every loose toolset, as the shipped shell sessions and scheduled jobs places do.
type openShelf struct{}

func (openShelf) Tools() []Def { return nil }

func (openShelf) Bundles() []Bundle {
	return []Bundle{{Surface: "cron", Title: "Scheduled jobs", Toolset: "web", Open: true},
		{Surface: "relay", Title: "Relay", Toolset: "web", Adds: []string{"mcp-notes"}}}
}

// placeWritten returns the place entry of surface as written.
func placeWritten(cfg *config.Config, surface string) map[string]any {
	entry, _ := cfg.Written(toolsconfig.Places + "." + surface).(map[string]any)
	return entry
}

// TestPlacesNeverLoseWhatAServerThatIsAwayGivesThem verifies that /doctor fix leaves a place as it is whenever the change would alter what
// the place has once an MCP server or an extension that is away runs: a toolset of such a server the place turns on stays on (taking it
// off would take its tools away from the place then), and a place with no tools is not reset when it takes tools from such a server
// through a toolset of the person's own, through a wildcard, or by taking in every loose toolset while a server or an extension that
// lists toolsets is away. A place with no tools that turns off all of that, or that nothing away could give tools, is reset as the owner's
// repair does.
func TestPlacesNeverLoseWhatAServerThatIsAwayGivesThem(t *testing.T) {
	host, cfg := placesHost(t)
	host.Register(awayShelf{})
	host.Register(openShelf{})
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceOn: []any{"mcp-notes", "webb"}}})
	problems := host.PlaceProblems(cfg)
	kept := placesFound(t, problems, "unknown:telegram:on:mcp-notes")
	if kept.Repairable() || !strings.HasPrefix(kept.Fix, "It may be a toolset or tool of an MCP server or an extension that is not running, "+
		"which Telegram has when it runs. If not, remove mcp-notes from Turned on for Telegram") {
		t.Errorf("turned on toolset of a server that is away: repairable %t, fix %q", kept.Repairable(), kept.Fix)
	}
	if done, err := host.Repair(cfg, kept); err == nil {
		t.Errorf("Repair(%s) = %q, want it refused", kept.Key, done)
	}
	if typo := placesFound(t, problems, "unknown:telegram:on:webb"); !typo.Repairable() {
		t.Error("unknown:telegram:on:webb, a name nothing could provide, is not repairable")
	} else if done, err := host.Repair(cfg, typo); err != nil || done != "Removed webb from Turned on for Telegram." {
		t.Errorf("Repair(unknown:telegram:on:webb) = %q, %v", done, err)
	}
	if on := cfg.GetStringSlice(placeKey("telegram", toolsconfig.PlaceOn)); !slices.Equal(on, []string{"mcp-notes"}) {
		t.Errorf("Telegram turns on %v after the repairs, want [mcp-notes]", on)
	}
	bare := func(entries map[string]map[string]any, key string) PlaceProblem {
		t.Helper()
		placesSaved(t, cfg, entries)
		return placesFound(t, host.PlaceProblems(cfg), key)
	}
	cases := []struct {
		about      string
		entries    map[string]map[string]any
		key        string
		repairable bool
	}{
		{"based on a toolset of the person's own that holds the toolset of a server that is away",
			map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "mine"}}, "empty:telegram", false},
		{"based on a toolset of the person's own that holds the wildcard, which takes in the toolset of a server that is away once it runs",
			map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "wild", toolsconfig.PlaceOff: []any{"core", "board"}}}, "empty:telegram",
			false},
		{"taking in every loose toolset while a server is away", map[string]map[string]any{"cron": {toolsconfig.PlaceOff: []any{"web",
			"chats", "board"}}}, "empty:cron", false},
		{"taking in every loose toolset but turning off that of the server that is away", map[string]map[string]any{"cron": {
			toolsconfig.PlaceOff: []any{"web", "chats", "board", "mcp-notes"}}}, "empty:cron", true},
		{"turning off every toolset", map[string]map[string]any{"cron": {toolsconfig.PlaceOff: []any{"all"}}}, "empty:cron", true},
		{"based on a toolset of the person's own that holds nothing away", map[string]map[string]any{"telegram": {
			toolsconfig.PlaceBase: "plain"}}, "empty:telegram", true},
		{"whose shipped additions name the toolset of a server that is away", map[string]map[string]any{"relay": {
			toolsconfig.PlaceOff: []any{"web"}}}, "empty:relay", false},
	}
	if err := cfg.Set(toolsconfig.Toolsets, map[string]any{"mine": map[string]any{toolsconfig.SetMembers: []any{"chats", "mcp-notes"}},
		"plain": map[string]any{toolsconfig.SetMembers: []any{"chats"}}, "wild": map[string]any{toolsconfig.SetMembers: []any{"all"}}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		empty := bare(c.entries, c.key)
		if empty.Repairable() != c.repairable {
			t.Errorf("place %s: repairable %t, want %t (fix %q)", c.about, empty.Repairable(), c.repairable, empty.Fix)
		}
		if _, err := host.Repair(cfg, empty); (err == nil) != c.repairable {
			t.Errorf("place %s: Repair error %v, want refused %t", c.about, err, !c.repairable)
		}
	}
	// A stopped extension that runs code may register any toolset, so a place taking in every loose toolset is not reset while it is
	// stopped, even turning off that of the server that is away.
	host.Register(blindShelf{})
	if empty := bare(map[string]map[string]any{"cron": {toolsconfig.PlaceOff: []any{"web", "chats", "board", "mcp-notes"}}}, "empty:cron"); empty.Repairable() {
		t.Error("place taking in every loose toolset while an extension that runs code is stopped is repairable, want it left as it is")
	}
}

// TestPlaceNamesAreWrittenAsMeantAndKeepReferences verifies that a place's base, turned on or turned off name written in another letter
// case than a listed toolset or tool is repaired by writing it as that one, that every repair writes only the field it changes as
// written, so ${NAME} references stay references, and that a name only a reference holds is left to the variable: no repair.
func TestPlaceNamesAreWrittenAsMeantAndKeepReferences(t *testing.T) {
	host, cfg := placesHost(t)
	t.Setenv("ICEBATH_TEST_ON", "file")
	t.Setenv("ICEBATH_TEST_GHOST", "ghostly")
	t.Setenv("ICEBATH_TEST_BASE", "icebat")
	t.Setenv("ICEBATH_TEST_BOTH", "web")
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "Core", toolsconfig.PlaceOn: []any{"WEB", "${ICEBATH_TEST_ON}"},
		toolsconfig.PlaceOff: []any{" Terminal", "${ICEBATH_TEST_GHOST}", "ghost"}}})
	problems := host.PlaceProblems(cfg)
	for key, want := range map[string]string{
		"unknown:telegram:toolset:Core": "Telegram now uses base toolset core.",
		"unknown:telegram:on:WEB":       "Wrote WEB as web in Turned on for Telegram.",
		"unknown:telegram:off:Terminal": "Wrote Terminal as terminal in Turned off for Telegram.",
		"unknown:telegram:off:ghost":    "Removed ghost from Turned off for Telegram.",
	} {
		problem := placesFound(t, problems, key)
		if !problem.Repairable() {
			t.Errorf("%s is not repairable (fix %q)", key, problem.Fix)
			continue
		}
		if done, err := host.Repair(cfg, problem); err != nil || done != want {
			t.Errorf("Repair(%s) = %q, %v, want %q", key, done, err, want)
		}
	}
	held := placesFound(t, problems, "unknown:telegram:off:ghostly")
	if held.Repairable() || !strings.Contains(held.Fix, "A variable Turned off for Telegram, in Places under Tools in /settings refers to holds ghostly") {
		t.Errorf("name only a variable holds: repairable %t, fix %q", held.Repairable(), held.Fix)
	}
	if done, err := host.Repair(cfg, held); err == nil {
		t.Errorf("Repair(%s) = %q, want it refused", held.Key, done)
	}
	entry := placeWritten(cfg, "telegram")
	if entry[toolsconfig.PlaceBase] != "core" || !slices.Equal(entry[toolsconfig.PlaceOn].([]any), []any{"web", "${ICEBATH_TEST_ON}"}) ||
		!slices.Equal(entry[toolsconfig.PlaceOff].([]any), []any{"terminal", "${ICEBATH_TEST_GHOST}"}) {
		t.Errorf("Telegram written after the repairs = %v, want base core, on [web ${ICEBATH_TEST_ON}], off [terminal ${ICEBATH_TEST_GHOST}]", entry)
	}
	if left := placesKeys(host.PlaceProblems(cfg)); !slices.Equal(left, []string{"unknown:telegram:off:ghostly"}) {
		t.Errorf("problems left = %v, want only the name the variable holds", left)
	}
	// Resetting an unknown base removes only the base, keeping the references of the other fields.
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "icebath", toolsconfig.PlaceOn: []any{"${ICEBATH_TEST_ON}"}}})
	if done, err := host.Repair(cfg, placesFound(t, host.PlaceProblems(cfg), "unknown:telegram:toolset:icebath")); err != nil ||
		done != "Telegram now uses its default toolset, icebath-cli." {
		t.Errorf("Repair(unknown base) = %q, %v", done, err)
	}
	if entry := placeWritten(cfg, "telegram"); len(entry) != 1 || !slices.Equal(entry[toolsconfig.PlaceOn].([]any), []any{"${ICEBATH_TEST_ON}"}) {
		t.Errorf("Telegram written after resetting its base = %v, want only on [${ICEBATH_TEST_ON}]", entry)
	}
	// A base, a name turned on as well as off, or a name turned on that is never offered there, that only a variable holds is the
	// variable's to change.
	t.Setenv("ICEBATH_TEST_UNOFFERED", "dm_send")
	placesSaved(t, cfg, map[string]map[string]any{"telegram": {toolsconfig.PlaceBase: "${ICEBATH_TEST_BASE}",
		toolsconfig.PlaceOn: []any{"${ICEBATH_TEST_UNOFFERED}"}}, "webhook": {toolsconfig.PlaceOn: []any{"${ICEBATH_TEST_BOTH}"},
		toolsconfig.PlaceOff: []any{"web"}}})
	problems = host.PlaceProblems(cfg)
	for _, key := range []string{"unknown:telegram:toolset:icebat", "both:webhook:web", "unoffered:telegram:on:dm_send"} {
		problem := placesFound(t, problems, key)
		if problem.Repairable() {
			t.Errorf("%s, a name only a variable holds, is repairable", key)
		}
		if done, err := host.Repair(cfg, problem); err == nil {
			t.Errorf("Repair(%s) = %q, want it refused", key, done)
		}
	}
	if base := placeWritten(cfg, "telegram")[toolsconfig.PlaceBase]; base != "${ICEBATH_TEST_BASE}" {
		t.Errorf("Telegram's base written after the refused repair = %v, want the reference", base)
	}
}

// TestPlaceSettingsKeepWhatComesBackAndRespell verifies the places setting as /settings and the settings check see it: the entry of a
// place no place lists now is kept while something away may register the chat app it belongs to (a stopped extension that registered
// it when it last ran, or that has not run, so its chat apps cannot be named), and is the owner's mistake otherwise, a misspelled place
// among them; and a name a place or a toolset of the person's own is written with, typed in another letter case than a listed toolset or
// tool, is written as that one, as the disabled tools and debug logs lists are.
func TestPlaceSettingsKeepWhatComesBackAndRespell(t *testing.T) {
	host, cfg := placesHost(t)
	_, places, ok := cfg.Setting(toolsconfig.Places)
	if !ok || places.Entry == nil || places.Entry.Away == nil {
		t.Fatal("the places setting does not say which place entries may come back")
	}
	if places.Entry.Away(cfg, "chatapp") {
		t.Error("place entry kept with nothing away, want it the owner's mistake")
	}
	host.Register(chatShelf{})
	if !places.Entry.Away(cfg, "chatapp") || places.Entry.Away(cfg, "chatpap") || places.Entry.Away(cfg, " ") {
		t.Error("place entry of a stopped extension's chat app not kept, or a misspelled or blank place kept")
	}
	host.Register(blindShelf{})
	if !places.Entry.Away(cfg, "chatpap") {
		t.Error("place entry not kept while an extension that runs code, whose chat apps cannot be named, is stopped")
	}
	for key, want := range map[string]any{
		placeKey("telegram", toolsconfig.PlaceOff):               []any{"terminal", "${ICEBATH_TEST_KEPT}", "ghost"},
		placeKey("telegram", toolsconfig.PlaceOn):                []any{"terminal", "${ICEBATH_TEST_KEPT}", "ghost"},
		placeKey("telegram", toolsconfig.PlaceBase):              "core",
		toolsconfig.Toolsets + ".mine." + toolsconfig.SetMembers: []any{"terminal", "${ICEBATH_TEST_KEPT}", "ghost"},
	} {
		table, path, under := cfg.Under(key)
		if !under {
			t.Fatalf("%s is not under a table", key)
		}
		field, declared := table.Part(path)
		if !declared {
			t.Fatalf("%s is not a declared field", key)
		}
		var typed any = []any{"Terminal", "${ICEBATH_TEST_KEPT}", "ghost"}
		if _, text := want.(string); text {
			typed = "CORE"
		}
		checked, err := field.Check(typed)
		if err != nil {
			t.Fatalf("Check(%s) = %v", key, err)
		}
		if list, isList := want.([]any); isList {
			got, _ := checked.([]string)
			if len(got) != len(list) || got[0] != "terminal" || got[1] != "${ICEBATH_TEST_KEPT}" || got[2] != "ghost" {
				t.Errorf("Check(%s, %v) = %#v, want %v", key, typed, checked, list)
			}
			continue
		}
		if checked != want {
			t.Errorf("Check(%s, %v) = %#v, want %v", key, typed, checked, want)
		}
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
	want := []string{"Shell sessions now uses its default toolset, icebath-cli.", "Removed webb from Turned on for Telegram.",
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
