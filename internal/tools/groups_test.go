package tools

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// groupShelf registers static tools and group declarations for Group merge and Turn tests.
type groupShelf struct {
	defs   []Def
	groups []Group
}

func (s groupShelf) Tools() []Def    { return s.defs }
func (s groupShelf) Groups() []Group { return s.groups }

// groupsTestHost creates an isolated Tools host and root config with registrants attached.
func groupsTestHost(t *testing.T, registrants ...Registrant) (*Tools, *config.Config) {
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
	for _, registrant := range registrants {
		host.Register(registrant)
	}
	return host, cfg
}

// TestRegistryGroupsMergeOrderPrecedence verifies that the declaration that sorts first leads the merged Sections, Link, ManagedState,
// and ManagedNote whatever the registration order, that one external declaration makes the group external, and that nested registries
// and profile-scoped groups merge as their own.
func TestRegistryGroupsMergeOrderPrecedence(t *testing.T) {
	t.Parallel()
	leadingDecl := Group{
		Title:        "Browser",
		Order:        40,
		Sections:     []string{"tools.browser", "shared.section"},
		ManagedState: "Leading state",
		ManagedNote:  "Leading note.",
		Link: &GroupLink{
			ConfigSection: "browser",
			ResourceID:    "main",
			Label:         "Browser",
			Guidance:      "Open Browser (/browser).",
			SlashCommand:  "browser",
		},
	}
	otherDecl := Group{
		Title:        "Browser",
		Sections:     []string{"shared.section", "tools.camofox"},
		Management:   ManageExternal,
		ManagedState: "Other state",
		ManagedNote:  "Other note.",
		Link: &GroupLink{
			ConfigSection: "camofox",
			ResourceID:    "camofox-id",
			Label:         "Camofox",
			Guidance:      "Open Camofox.",
			SlashCommand:  "settings camofox",
		},
	}

	build := func(first, second Group) Group {
		r := &Registry{}
		r.Register(groupShelf{groups: []Group{first}})
		r.Register(groupShelf{groups: []Group{second}})
		groups := r.Groups()
		if len(groups) != 1 {
			t.Fatalf("Groups() len = %d, want 1", len(groups))
		}
		return groups[0]
	}

	aFirst := build(leadingDecl, otherDecl)
	bFirst := build(otherDecl, leadingDecl)
	if !reflect.DeepEqual(aFirst, bFirst) {
		t.Fatalf("registration order changed merged Group:\nleading-first: %+v (link=%+v)\nother-first:   %+v (link=%+v)",
			aFirst, aFirst.Link, bFirst, bFirst.Link)
	}
	wantSections := []string{"tools.browser", "shared.section", "tools.camofox"}
	if !slices.Equal(aFirst.Sections, wantSections) {
		t.Errorf("Sections = %v, want %v", aFirst.Sections, wantSections)
	}
	if aFirst.Order != 40 || !aFirst.External() {
		t.Errorf("Order/External = (%d, %t), want (40, true)", aFirst.Order, aFirst.External())
	}
	if aFirst.ManagedState != "Leading state" || aFirst.ManagedNote != "Leading note." {
		t.Errorf("ManagedState/Note = (%q, %q), want the leading values", aFirst.ManagedState, aFirst.ManagedNote)
	}
	if !reflect.DeepEqual(aFirst.Link, leadingDecl.Link) {
		t.Errorf("Link = %+v, want the leading link %+v, since the two lead to different sections", aFirst.Link, leadingDecl.Link)
	}

	// The lower Order leads whatever the registration order, and a link that names no section fills in the one that does.
	lowerOrder := Group{Title: "Files", Order: 10, Sections: []string{"tools.files"}, Link: &GroupLink{ConfigSection: "tools.files"}}
	higherOrder := Group{Title: "Files", Order: 25, Sections: []string{"tools.checkpoints"}, Management: ManageExternal, ManagedState: "External",
		ManagedNote: "From the other.", Link: &GroupLink{Label: "Files settings", Guidance: "Open files settings.", SlashCommand: "settings tools.files"}}
	loFirst := build(lowerOrder, higherOrder)
	hiFirst := build(higherOrder, lowerOrder)
	if !reflect.DeepEqual(loFirst, hiFirst) {
		t.Fatalf("non-zero order merge differed:\nlo-first: %+v (link=%+v)\nhi-first: %+v (link=%+v)", loFirst, loFirst.Link, hiFirst, hiFirst.Link)
	}
	if loFirst.Order != 10 || !slices.Equal(loFirst.Sections, []string{"tools.files", "tools.checkpoints"}) {
		t.Errorf("Order/Sections = (%d, %v), want (10, [tools.files tools.checkpoints])", loFirst.Order, loFirst.Sections)
	}
	if !loFirst.External() || loFirst.ManagedState != "External" || loFirst.ManagedNote != "From the other." {
		t.Errorf("inherited external state = (%t, %q, %q)", loFirst.External(), loFirst.ManagedState, loFirst.ManagedNote)
	}
	if loFirst.Link == nil || loFirst.Link.ConfigSection != "tools.files" || loFirst.Link.Label != "Files settings" ||
		loFirst.Link.Guidance != "Open files settings." || loFirst.Link.SlashCommand != "settings tools.files" {
		t.Errorf("merged Link = %+v, want the section of one and the wording of the other", loFirst.Link)
	}

	// Changing a merged group leaves the declarations it was made from as they were.
	loFirst.Sections[0] = "mutated"
	loFirst.Link.Label = "mutated"
	if lowerOrder.Sections[0] != "tools.files" || lowerOrder.Link.Label != "" || higherOrder.Link.Label != "Files settings" {
		t.Fatal("changing a merged Group changed a registrant's declaration")
	}

	// Distinct profiles sharing a Title stay separate, and nested registries merge with outer declarations.
	nested := &Registry{}
	nested.Register(groupShelf{groups: []Group{{Title: "Files", Sections: []string{"tools.worktrees"}}}})
	outer := &Registry{}
	outer.Register(groupShelf{groups: []Group{
		{Title: "Files", Order: 10, Sections: []string{"tools.files"}},
		{Title: "Files", Profile: "work", Order: 5, Sections: []string{"work.files"}},
	}})
	outer.Register(nested)
	got := outer.Groups()
	if len(got) != 2 {
		t.Fatalf("outer Groups() len = %d, want 2 (%+v)", len(got), got)
	}
	if got[0].Profile != "" || !slices.Equal(got[0].Sections, []string{"tools.files", "tools.worktrees"}) {
		t.Errorf("global Files group = %+v", got[0])
	}
	if got[1].Profile != "work" || !slices.Equal(got[1].Sections, []string{"work.files"}) {
		t.Errorf("work Files group = %+v", got[1])
	}
}

// TestGroupNoteTellsWhereAnExternalGroupIsManaged verifies that a group is external only when it says so, and that its note is the
// declared sentence, finished with a period, or the plain sentence every external group falls back to.
func TestGroupNoteTellsWhereAnExternalGroupIsManaged(t *testing.T) {
	t.Parallel()
	declared := Group{Title: "sample", Management: ManageExternal, ManagedNote: "Tools from sample are managed on its server settings page."}
	if !declared.External() || declared.Note() != "Tools from sample are managed on its server settings page." {
		t.Errorf("declared group = external:%t note:%q", declared.External(), declared.Note())
	}
	plain := Group{Title: "remote", Management: ManageExternal}
	if got := plain.Note(); got != "Tools from remote are managed outside the Tools screen." {
		t.Errorf("Note() with none declared = %q", got)
	}
	if inline := (Group{Title: "inline", Sections: []string{"tools.files"}, Link: &GroupLink{ConfigSection: "tools.files"}}); inline.External() {
		t.Error("a group with a link but inline management reported itself external")
	}
	unterminated := Group{Title: "ext", ManagedNote: "  Manage ext in /extensions  "}
	if got := unterminated.Note(); got != "Manage ext in /extensions." {
		t.Errorf("Note() = %q, want %q", got, "Manage ext in /extensions.")
	}
}

// TestTurnUsesGroupManagedNote verifies Turn skips externally managed groups, tells where each is managed in the group's own words or
// the plain fallback, and honors profile-scoped group overrides.
func TestTurnUsesGroupManagedNote(t *testing.T) {
	noop := func(context.Context, *Call) string { return "" }
	shelf := groupShelf{
		defs: []Def{
			{Name: "read_file", Toolset: "files", Title: "Read file", Group: "Files", Schema: Schema("Read", nil, nil), Handler: noop},
			{Name: "github_issue", Toolset: "github", Title: "Create issue", Group: "github", Schema: Schema("Issue", nil, nil), Handler: noop},
			{Name: "remote_ping", Toolset: "remote", Title: "Remote ping", Group: "remote", Schema: Schema("Ping", nil, nil), Handler: noop},
			{Name: "ext_run", Toolset: "ext", Title: "Extension run", Group: "ext", Schema: Schema("Run", nil, nil), Handler: noop},
		},
		groups: []Group{
			{Title: "Files", Order: 10, Sections: []string{"tools.files"}},
			{Title: "Files", Profile: "locked", Order: 10, Management: ManageExternal, ManagedNote: "Files are locked for this profile."},
			{Title: "github", Management: ManageExternal, ManagedState: "Server-managed",
				ManagedNote: "Tools from github are managed on its MCP server settings page."},
			{Title: "remote", Management: ManageExternal},
			{Title: "ext", Management: ManageExternal, ManagedNote: "Manage ext in /extensions"},
		},
	}
	host, root := groupsTestHost(t, shelf)
	cfg := root.In("default")

	turned, err := host.Turn(cfg, []string{"github"}, false)
	if err != nil {
		t.Fatalf("Turn(github) error = %v", err)
	}
	if len(turned.Tools) != 0 || !slices.Equal(turned.Elsewhere, []string{"github"}) {
		t.Fatalf("Turn(github) tools=%v elsewhere=%v", turned.Tools, turned.Elsewhere)
	}
	wantGitHub := "Tools from github are managed on its MCP server settings page."
	if turned.Said != wantGitHub || !slices.Equal(turned.Notes, []string{wantGitHub}) {
		t.Errorf("Turn(github) said=%q notes=%v, want %q", turned.Said, turned.Notes, wantGitHub)
	}
	if slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), "github_issue") {
		t.Error("github_issue was added to disabled list")
	}

	turned, err = host.Turn(cfg, []string{"remote"}, false)
	if err != nil {
		t.Fatalf("Turn(remote) error = %v", err)
	}
	wantRemote := "Tools from remote are managed outside the Tools screen."
	if turned.Said != wantRemote {
		t.Errorf("Turn(remote) said = %q, want %q", turned.Said, wantRemote)
	}
	if strings.Contains(turned.Said, "server's settings page") {
		t.Errorf("Turn(remote) leaked hardcoded MCP copy: %q", turned.Said)
	}

	turned, err = host.Turn(cfg, []string{"ext"}, true)
	if err != nil {
		t.Fatalf("Turn(ext) error = %v", err)
	}
	if turned.Said != "Manage ext in /extensions." {
		t.Errorf("Turn(ext) said = %q, want %q", turned.Said, "Manage ext in /extensions.")
	}

	mixed, err := host.Turn(cfg, []string{"read_file", "github", "remote", "missing_tool"}, false)
	if err != nil {
		t.Fatalf("Turn(mixed) error = %v", err)
	}
	if len(mixed.Tools) != 1 || mixed.Tools[0].Name != "read_file" {
		t.Fatalf("Turn(mixed) tools = %v, want [read_file]", mixed.Tools)
	}
	if !slices.Equal(mixed.Elsewhere, []string{"github", "remote"}) || !slices.Equal(mixed.Unknown, []string{"missing_tool"}) {
		t.Fatalf("Turn(mixed) elsewhere=%v unknown=%v", mixed.Elsewhere, mixed.Unknown)
	}
	wantMixed := "Read file is now off. " + wantGitHub + " " + wantRemote + " Unknown tool or group: missing_tool."
	if mixed.Said != wantMixed {
		t.Errorf("Turn(mixed) said = %q, want %q", mixed.Said, wantMixed)
	}
	if !slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), "read_file") {
		t.Error("read_file was not recorded in disabled list")
	}

	// Profile-scoped external group overrides the global inline group on that profile.
	lockedCfg := root.In("locked")
	locked, err := host.Turn(lockedCfg, []string{"read_file"}, false)
	if err != nil {
		t.Fatalf("Turn(locked) error = %v", err)
	}
	if len(locked.Tools) != 0 || !slices.Equal(locked.Elsewhere, []string{"Files"}) || locked.Said != "Files are locked for this profile." {
		t.Errorf("Turn(locked) = tools:%d elsewhere:%v said:%q", len(locked.Tools), locked.Elsewhere, locked.Said)
	}
}

// TestDebugRecordsToolsetsByName verifies that the debug setting, which records the calls of the tools and toolsets it lists, holds a
// toolset's name, a custom toolset's name and a tool's name as valid values, never flagged for /doctor to repair away, and that a call
// of any tool such a name takes in is then recorded.
func TestDebugRecordsToolsetsByName(t *testing.T) {
	noop := func(context.Context, *Call) string { return "" }
	read := Def{Name: "read_file", Toolset: "files", Title: "Read file", Schema: Schema("Read", nil, nil), Handler: noop}
	other := Def{Name: "web_search", Toolset: "web", Title: "Search", Schema: Schema("Search", nil, nil), Handler: noop}
	host, root := groupsTestHost(t, groupShelf{defs: []Def{read, other}})
	cfg := root.In("default")
	if err := cfg.Set(toolsconfig.Toolsets, map[string]any{"research": map[string]any{toolsconfig.SetMembers: []any{"web"}}}); err != nil {
		t.Fatal(err)
	}
	var recorder *debugging
	for _, registrant := range host.registrants {
		if found, ok := registrant.(*debugging); ok {
			recorder = found
		}
	}
	if recorder == nil {
		t.Fatal("the Tools host registered no debugging registrant")
	}
	_, setting, ok := cfg.Setting(toolsconfig.Debug)
	if !ok {
		t.Fatal("the debug setting is not registered")
	}
	for _, c := range []struct {
		listed      string
		read, other bool
	}{{"files", true, false}, {"web_search", false, true}, {"research", false, true}, {CallTool, false, false}} {
		if err := cfg.Set(toolsconfig.Debug, []any{c.listed}); err != nil {
			t.Fatalf("Set(debug, [%s]) = %v, want it accepted", c.listed, err)
		}
		if cfg.Invalid(setting) {
			t.Errorf("debug [%s] is judged invalid, so /doctor would repair it away", c.listed)
		}
		if got, want := [2]bool{recorder.debugged(cfg, read), recorder.debugged(cfg, other)}, [2]bool{c.read, c.other}; got != want {
			t.Errorf("debug [%s]: debugged(read_file, web_search) = %v, want %v", c.listed, got, want)
		}
	}
}

// TestToolNamesTypedInAnotherCaseAreWrittenAsTheTool verifies that a tool or toolset written to the disabled tools or the debug setting
// in another letter case is written as the name it means, since every reader compares names exactly and "Read_File" written as typed
// would leave read_file turned on, while a name no running tool has is still written as typed.
func TestToolNamesTypedInAnotherCaseAreWrittenAsTheTool(t *testing.T) {
	noop := func(context.Context, *Call) string { return "" }
	read := Def{Name: "read_file", Toolset: "files", Title: "Read file", Schema: Schema("Read", nil, nil), Handler: noop}
	host, root := groupsTestHost(t, groupShelf{defs: []Def{read}})
	cfg := root.In("default")
	if _, found := host.named(&Env{Config: cfg}, read.Name); !found {
		t.Fatal("read_file is not offered before anything is disabled")
	}
	for key, c := range map[string]struct{ typed, want []any }{
		toolsconfig.Disabled: {[]any{" Read_File", "mcp__away__Tool"}, []any{"read_file", "mcp__away__Tool"}},
		toolsconfig.Debug:    {[]any{"FILES", "READ_FILE", "mcp__away__Tool"}, []any{"files", "read_file", "mcp__away__Tool"}},
	} {
		_, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("%s is not registered", key)
		}
		checked, err := setting.Check(c.typed)
		if err != nil {
			t.Fatalf("%s Check(%v) = %v", key, c.typed, err)
		}
		if err := cfg.Change(key, checked); err != nil {
			t.Fatalf("%s Change(%v) = %v", key, checked, err)
		}
		got := cfg.GetStringSlice(key)
		for _, want := range c.want {
			if !slices.Contains(got, want.(string)) {
				t.Errorf("%s written from %v = %v, want %v", key, c.typed, got, c.want)
			}
		}
	}
	env := &Env{Config: cfg}
	if _, found := host.named(env, read.Name); found {
		t.Error("read_file is still offered after the disabled tools were written as Read_File")
	}
}

// comingAndGoing offers its tools only while it runs, the way an MCP server's or an extension's tools come and go.
type comingAndGoing struct {
	running *bool
	defs    []Def
}

func (c comingAndGoing) Tools() []Def {
	if *c.running {
		return c.defs
	}
	return nil
}

// TestToolsThatComeAndGoStayListed verifies that a disabled or debugged tool of an MCP server or an extension that is not running stays
// a valid entry: it can be listed while the server is away, and the /doctor repair, which strips the invalid items of a list, never
// takes it off the disabled tools and so never turns it back on.
func TestToolsThatComeAndGoStayListed(t *testing.T) {
	noop := func(context.Context, *Call) string { return "" }
	running := true
	issue := Def{Name: "mcp__github__delete_repo", Toolset: "mcp-github", Title: "Delete repository", Schema: Schema("Delete", nil, nil),
		Handler: noop}
	_, root := groupsTestHost(t, comingAndGoing{running: &running, defs: []Def{issue}})
	cfg := root.In("default")
	if err := cfg.Set(toolsconfig.Disabled, []any{issue.Name}); err != nil {
		t.Fatal(err)
	}
	running = false
	for _, key := range []string{toolsconfig.Disabled, toolsconfig.Debug} {
		if err := cfg.Set(key, []any{issue.Name, "read_file"}); err != nil {
			t.Errorf("Set(%s) with a tool whose server is away = %v, want it accepted", key, err)
		}
		_, setting, ok := cfg.Setting(key)
		if !ok {
			t.Fatalf("%s is not registered", key)
		}
		if cfg.Invalid(setting) {
			t.Errorf("%s naming a tool whose server is away is judged invalid, so /doctor would strip it", key)
		}
		if got := cfg.GetStringSlice(key); !slices.Contains(got, issue.Name) {
			t.Errorf("%s = %v, want %s kept", key, got, issue.Name)
		}
	}
}
