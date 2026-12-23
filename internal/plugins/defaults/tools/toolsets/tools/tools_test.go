package tools

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// shelf maps each toolset to its registered tools for testing, including MCP and extra plugin toolsets.
var shelf = map[string][]string{
	"web": {"web_search", "web_extract"}, "terminal": {"terminal", "process_manage"},
	"file": {"read_file", "write_file", "patch", "search_files"}, "vision": {"vision_analyze"}, "video": {"video_analyze"},
	"image_gen": {"image_generate"}, "video_gen": {"video_generate"}, "skills": {"skills_list", "skill_view", "skill_manage"},
	"browser-use": {"browser_exec"}, "browser-cdp": {"browser_cdp", "browser_dialog"}, "browser": {"browser_vault"},
	"tts": {"text_to_speech"}, "todo": {"todo_list"}, "memory": {"memory"}, "session_search": {"session_search"}, "clarify": {"clarify"},
	"code_execution": {"execute_code"}, "delegation": {"delegate_task"}, "cronjob": {"cronjob"}, "kanban": {"kanban_show", "kanban_create"},
	"webhooks": {"webhook"}, "computer_use": {"computer_use"}, "connections": {"manage_connections"}, "projects": {"projects"},
	"messaging": {"send_message"}, "discord": {"discord"}, "discord_admin": {"discord_admin"}, "feishu_doc": {"feishu_doc_read"},
	"feishu_drive": {"feishu_drive_list_comments"}, "yuanbao": {"yb_send_dm"}, "spotify": {"spotify_play"}, "a2a": {"a2a_send"},
	"x_search": {"x_search"}, "mcp-github": {"mcp__github__create_issue"}, "google_meet": {"meet_join"},
	"matrix": {"matrix_create_room", "matrix_invite", "matrix_presence", "matrix_status"},
}

// stocked registers every tool in shelf as an executable test tool.
type stocked struct{}

func (stocked) Tools() []tools.Def {
	var defs []tools.Def
	for _, toolset := range slices.Sorted(maps.Keys(shelf)) {
		for _, name := range shelf[toolset] {
			defs = append(defs, tools.Def{Name: name, Toolset: toolset, Schema: tools.Schema("Run "+name, nil, nil),
				Handler: func(context.Context, *tools.Call) string { return "" }})
		}
	}
	return defs
}

// of returns the tool names belonging to the given toolsets.
func of(toolsets ...string) []string {
	var out []string
	for _, toolset := range toolsets {
		out = append(out, shelf[toolset]...)
	}
	return out
}

// without returns names with left removed, sorted and deduplicated.
func without(names []string, left ...string) []string {
	out := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(left, name) })
	slices.Sort(out)
	return slices.Compact(out)
}

// stock creates a test tools registry populated with shelf and built-in toolsets under a temp profile.
func stock(t *testing.T) (*tools.Tools, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := tools.New(cfg, hooks.New(cfg))
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	host.Register(stocked{})
	Register(&host.Registry)
	return host, cfg.In("default")
}

// names returns the sorted tool names from a selection.
func names(sel tools.Selection) []string {
	return slices.Sorted(maps.Keys(sel.Tools))
}

// TestEveryPlaceGetsItsBundle verifies toolset selection across all surfaces.
func TestEveryPlaceGetsItsBundle(t *testing.T) {
	host, cfg := stock(t)
	core := of("web", "terminal", "file", "vision", "image_gen", "skills", "browser-use", "browser-cdp", "browser", "tts", "todo", "memory",
		"session_search", "clarify", "code_execution", "delegation", "cronjob", "webhooks", "kanban", "computer_use", "connections")
	loose := of("messaging", "x_search", "mcp-github", "google_meet")
	every := append(slices.Clone(core), loose...)
	coding := without(core, of("kanban", "image_gen", "tts", "cronjob", "webhooks", "computer_use")...)
	cases := map[string][]string{
		"tui":            append(slices.Clone(every), of("projects")...),
		"cli":            every,
		"oneshot":        every,
		"local":          append(slices.Clone(every), of("projects")...),
		"cron":           every,
		"telegram":       every,
		"discord":        every,
		"whatsapp_cloud": every,
		"feishu":         append(slices.Clone(every), of("feishu_doc", "feishu_drive")...),
		"matrix":         append(slices.Clone(every), of("matrix")...),
		"yuanbao":        append(slices.Clone(every), of("yuanbao")...),
		"irc":            every,
		"kanban":         every,
		"batch":          every,
		"acp":            without(append(slices.Clone(coding), loose...), of("clarify", "messaging")...),
		"api_server":     without(every, of("kanban", "tts", "clarify", "computer_use", "messaging")...),
		"webhook":        of("web", "vision", "clarify"),
		"mcp-events":     of("web", "vision", "clarify"),
		"room":           without(every, "clarify"),
		"bots":           without(every, "clarify"),
		"meet":           without(every, "clarify"),
		"":               every,
	}
	for surface, want := range cases {
		got := names(host.Select(cfg, surface))
		if want = without(want); !slices.Equal(got, want) {
			t.Errorf("%q got %v, want %v", surface, got, want)
		}
	}
	// Offered tools for a surface match its selected bundle.
	var offered []string
	for _, def := range host.Offered(&tools.Env{Config: cfg, Platform: "webhook"}) {
		offered = append(offered, def.Name)
	}
	if want := without(of("web", "vision", "clarify")); !slices.Equal(offered, want) {
		t.Errorf("webhook offered %v, want %v", offered, want)
	}
}

// TestEveryCompositeResolves verifies resolution and cycle-freedom across all built-in composites.
func TestEveryCompositeResolves(t *testing.T) {
	host, cfg := stock(t)
	sets := host.Sets(cfg)
	core := of("web", "terminal", "file", "vision", "image_gen", "skills", "browser-use", "browser-cdp", "browser", "tts", "todo", "memory",
		"session_search", "clarify", "code_execution", "delegation", "cronjob", "webhooks", "kanban", "computer_use", "connections")
	cases := map[string][]string{
		"debugging":          of("terminal", "web", "file"),
		"safe":               of("web", "vision", "image_gen"),
		"search":             {"web_search"},
		"browser":            of("browser-use", "browser-cdp", "browser"),
		"coding":             without(core, of("kanban", "image_gen", "tts", "cronjob", "webhooks", "computer_use")...),
		"icebath-cli":        core,
		"icebath-discord":    core,
		"icebath-feishu":     append(slices.Clone(core), of("feishu_doc", "feishu_drive")...),
		"icebath-matrix":     append(slices.Clone(core), of("matrix")...),
		"icebath-acp":        without(core, of("kanban", "image_gen", "tts", "cronjob", "webhooks", "computer_use", "clarify")...),
		"icebath-api-server": without(core, of("kanban", "tts", "clarify", "computer_use")...),
		"icebath-webhook":    of("web", "vision", "clarify"),
		"icebath-gateway":    append(slices.Clone(core), of("matrix", "feishu_doc", "feishu_drive", "yuanbao")...),
		"discord":            {"discord"},
	}
	for name, want := range cases {
		set, ok := sets.Find(name)
		if !ok {
			t.Errorf("missing toolset %s", name)
			continue
		}
		if got := slices.Sorted(maps.Keys(set.Tools)); !slices.Equal(got, without(want)) {
			t.Errorf("%s resolved to %v, want %v", name, got, without(want))
		}
		if set.Cycle != "" || len(set.Missing) > 0 {
			t.Errorf("%s has errors: cycle=%q missing=%v", name, set.Cycle, set.Missing)
		}
	}
	if problems := sets.Problems(); len(problems) > 0 {
		t.Errorf("built-in toolsets have problems: %v", problems)
	}
	if sets.Known("nope") || !sets.Known("all") || !sets.Known("web_search") {
		t.Error("sets.Known returned unexpected result")
	}
}

// TestOwnCompositesAndCycles verifies user-defined composites, cycle rejection, missing member reporting, and built-in name protection.
func TestOwnCompositesAndCycles(t *testing.T) {
	host, cfg := stock(t)
	own := toolsconfig.Toolsets + "."
	if err := cfg.Change(own+"research", map[string]any{toolsconfig.SetMembers: []any{"safe", "browser", "session_search", "todo_list"}}); err != nil {
		t.Fatal(err)
	}
	set, ok := host.Sets(cfg).Find("research")
	want := without(append(of("web", "vision", "image_gen", "browser-use", "browser-cdp", "browser", "session_search"), "todo_list"))
	if got := slices.Sorted(maps.Keys(set.Tools)); !ok || !set.Own || !slices.Equal(got, want) {
		t.Fatalf("research resolved to %v, want %v", got, want)
	}
	if path := set.Tools["web_search"]; !slices.Equal(path, []string{"research", "safe", "web"}) {
		t.Errorf("web_search path = %v, want [research safe web]", path)
	}
	if err := cfg.Change(own+"deep", map[string]any{toolsconfig.SetMembers: []any{"research"}}); err != nil {
		t.Fatal(err)
	}
	err := cfg.Change(own+"research", map[string]any{toolsconfig.SetMembers: []any{"web", "deep"}})
	if err == nil || !strings.Contains(err.Error(), "research includes itself through deep") {
		t.Fatalf("expected cycle error saving research, got: %v", err)
	}
	if err := cfg.Change(own+"loop", map[string]any{toolsconfig.SetMembers: []any{"loop"}}); err == nil ||
		!strings.Contains(err.Error(), "The toolset loop includes itself.") {
		t.Fatalf("expected self-cycle error saving loop, got: %v", err)
	}
	if err := cfg.Change(own+"web", map[string]any{toolsconfig.SetMembers: []any{"file"}}); err == nil {
		t.Fatal("expected error overwriting built-in toolset name")
	}
	// Cycles introduced externally in config layers must be rejected during resolution.
	looped := cfg.With(&config.Layer{Values: map[string]any{toolsconfig.Toolsets: map[string]any{
		"a": map[string]any{toolsconfig.SetMembers: []any{"web", "b"}}, "b": map[string]any{toolsconfig.SetMembers: []any{"c"}},
		"c": map[string]any{toolsconfig.SetMembers: []any{"a", "ghost"}}},
		toolsconfig.Places: map[string]any{"telegram": map[string]any{toolsconfig.PlaceBase: "a"}}}})
	sets := host.Sets(looped)
	a, _ := sets.Find("a")
	if a.Cycle != "The toolset a includes itself through b and c." || len(a.Tools) != 0 {
		t.Errorf("a was not rejected: cycle=%q tools=%v", a.Cycle, a.Tools)
	}
	if c, _ := sets.Find("c"); !slices.Equal(c.Missing, []string{"ghost"}) {
		t.Errorf("c.Missing = %v, want [ghost]", c.Missing)
	}
	sel := host.Select(looped, "telegram")
	if len(sel.Tools) != len(of("messaging", "x_search", "mcp-github", "google_meet")) ||
		!slices.Contains(sel.Problems, "The toolset a includes itself through b and c.") {
		t.Errorf("telegram selection with cyclic base gave tools=%v problems=%v", names(sel), sel.Problems)
	}
}

// TestPlacesChangeAndRunsHold verifies surface overrides, per-run tool restrictions, and opt-in disabled toolsets.
func TestPlacesChangeAndRunsHold(t *testing.T) {
	host, cfg := stock(t)
	said, err := host.Arrange(cfg, "webhook", tools.Arrangement{Turn: []string{"terminal"}, On: true})
	if err != nil || !strings.Contains(said, "terminal") {
		t.Fatalf("enabling terminal for webhook gave %q, %v", said, err)
	}
	if _, err := host.Arrange(cfg, "webhook", tools.Arrangement{Turn: []string{"clarify"}, On: false}); err != nil {
		t.Fatal(err)
	}
	sel := host.Select(cfg, "webhook")
	if want := without(of("web", "vision", "terminal")); !slices.Equal(names(sel), want) {
		t.Errorf("webhook tools after override = %v, want %v", names(sel), want)
	}
	if origin := sel.Tools["process_manage"]; origin.By != tools.ByOn || !slices.Equal(origin.Path, []string{"terminal"}) {
		t.Errorf("process_manage origin = (%v, %v)", origin.By, origin.Path)
	}
	if _, err := host.Arrange(cfg, "discord", tools.Arrangement{Turn: []string{"discord"}, On: true}); err != nil {
		t.Fatal(err)
	}
	if !host.Select(cfg, "discord").Holds("discord") || host.Select(cfg, "telegram").Holds("discord") {
		t.Error("enabling discord toolset on discord surface leaked or failed")
	}
	base := "debugging"
	if _, err := host.Arrange(cfg, "cli", tools.Arrangement{Base: &base}); err != nil {
		t.Fatal(err)
	}
	if want := without(append(of("terminal", "web", "file"), of("messaging", "x_search", "mcp-github", "google_meet")...)); !slices.Equal(
		names(host.Select(cfg, "cli")), want) {
		t.Errorf("cli with debugging base = %v, want %v", names(host.Select(cfg, "cli")), want)
	}
	if _, err := host.Arrange(cfg, "webhook", tools.Arrangement{Reset: true}); err != nil {
		t.Fatal(err)
	}
	if want := without(of("web", "vision", "clarify")); !slices.Equal(names(host.Select(cfg, "webhook")), want) {
		t.Errorf("webhook after reset = %v, want %v", names(host.Select(cfg, "webhook")), want)
	}
	if _, err := host.Arrange(cfg, "nowhere", tools.Arrangement{Reset: true}); err == nil {
		t.Error("expected error resetting nonexistent surface")
	}
	held := cfg.With(&config.Layer{Values: map[string]any{toolsconfig.Held: true, toolsconfig.Only: []any{"debugging", "kanban", "ghost"}}})
	sel = host.Select(held, "webhook")
	if want := without(of("terminal", "web", "file", "kanban")); !slices.Equal(names(sel), want) {
		t.Errorf("held run tools = %v, want %v", names(sel), want)
	}
	if !slices.Contains(sel.Problems, "No toolset or tool is called ghost.") {
		t.Errorf("missing held toolset problem not reported: %v", sel.Problems)
	}
}
