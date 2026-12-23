package server

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/tools/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

type testShelf struct {
	defs   []tools.Def
	groups []tools.Group
}

func (s testShelf) Tools() []tools.Def    { return s.defs }
func (s testShelf) Groups() []tools.Group { return s.groups }

func testHost(t *testing.T, sections config.Sections, registrants ...tools.Registrant) (*tools.Tools, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := tools.New(cfg, hooks.New(cfg))
	if len(sections) > 0 {
		cfg.Register(sections)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, registrant := range registrants {
		host.Register(registrant)
	}
	return host, cfg
}

func tagPayload(text string) string {
	var b strings.Builder
	for _, r := range text {
		b.WriteRune(0xE0000 + r)
	}
	return b.String()
}

func TestListedPopulatesDisplayAndGroups(t *testing.T) {
	nop := func(context.Context, *tools.Call) string { return "" }
	hostileServer := "dirty\x1b]0;pwn\x07" + tagPayload("hidden") + "\u202e"
	host, cfg := testHost(t, config.Sections{
		{Key: "tools.files", Parent: "tools", Title: "Files"},
		{Key: "tools.checkpoints", Parent: "tools", Title: "Checkpoints"},
		{Key: "terminal", Title: "Terminal"},
		{Key: "custom", Title: "Custom"},
		{Key: "custom.area", Parent: "custom", Title: "Custom Area"},
	}, testShelf{
		defs: []tools.Def{
			{
				Name:     "patch",
				Toolset:  "files",
				Title:    "Patch file",
				About:    "Edit a file in place",
				Group:    "Files",
				Icon:     tools.IconEdit,
				Subject:  "path",
				Line:     "offset",
				View:     "patch_view",
				ViewKind: tools.ViewDiff,
				Schema:   map[string]any{"description": "Apply targeted edits."},
				Handler:  nop,
			},
			{
				Name:    "todo",
				Toolset: "todo",
				Title:   "Task list",
				About:   "Track work items",
				Group:   "Planning",
				Icon:    tools.IconPlan,
				Tasks:   true,
				Schema:  map[string]any{"description": "Manage tasks."},
				Handler: nop,
			},
			{
				Name:     "terminal",
				Toolset:  "terminal",
				Title:    "Terminal",
				Group:    "Terminal",
				Icon:     tools.IconShell,
				Subject:  "command",
				ViewKind: tools.ViewTerminal,
				Schema:   map[string]any{"description": "Run commands."},
				Handler:  nop,
			},
			{
				Name:     "mcp__github__create_issue",
				Toolset:  "mcp-github",
				Title:    "github · Create issue",
				Action:   "Create issue",
				Group:    "github",
				Icon:     tools.IconServer,
				View:     "mcp",
				ViewKind: tools.ViewContentBlocks,
				MCP:      "github",
				Schema:   map[string]any{"description": "Create an issue."},
				Handler:  nop,
			},
			{
				Name:     "mcp__dirty__ping",
				Toolset:  "mcp-dirty",
				Title:    "dirty · Ping",
				Action:   "Ping",
				Group:    "dirty",
				Icon:     tools.IconServer,
				View:     "mcp",
				ViewKind: tools.ViewContentBlocks,
				MCP:      "dirty",
				Schema:   map[string]any{"description": "Ping dirty."},
				Handler:  nop,
			},
			{
				Name:    "area_tool",
				Toolset: "area_set",
				Title:   "Area tool",
				Group:   "Area Only",
				Schema:  map[string]any{"description": "Uses area."},
				Handler: nop,
			},
		},
		groups: []tools.Group{
			{
				Title:    "Files",
				Order:    10,
				Sections: []string{"tools.files", "tools.checkpoints", "tools.unregistered"},
			},
			{
				Title: "Terminal",
				Order: 20,
				Link: &tools.GroupLink{
					ConfigSection: "terminal",
					Label:         "Terminal",
					Guidance:      "Open terminal settings in /sandbox.",
					SlashCommand:  "sandbox",
				},
			},
			{
				Title:        "github",
				Management:   tools.ManageExternal,
				ManagedState: "Server-managed",
				ManagedNote:  "Tools from github are managed with /mcp tools github.",
				Link: &tools.GroupLink{
					ConfigSection: "tools.mcp",
					ResourceID:    "github",
					Label:         "Manage github",
					Guidance:      "Choose the tools of MCP server github with /mcp tools github.",
					SlashCommand:  "mcp tools github",
				},
			},
			{
				Title:        "dirty",
				Management:   tools.ManageExternal,
				ManagedState: "Server-" + hostileServer,
				ManagedNote:  "Tools from " + hostileServer + " stay outside.",
				Link: &tools.GroupLink{
					ConfigSection: "tools.mcp",
					ResourceID:    "dirty",
					Label:         "Manage " + hostileServer,
					Guidance:      "Open " + hostileServer + ".",
					SlashCommand:  "mcp dirty",
				},
			},
			{
				Title: "Area Only",
				Order: 30,
				Link:  &tools.GroupLink{ConfigSection: "custom.area", ResourceID: "item-1"},
			},
		},
	})

	resp := Listed(context.Background(), host, cfg, nil)

	toolsByName := map[string]*toolsv1.Tool{}
	for _, tool := range resp.GetTools() {
		toolsByName[tool.GetName()] = tool
	}
	patch := toolsByName["patch"]
	if patch == nil {
		t.Fatal("Listed omitted patch tool")
	}
	display := patch.GetDisplay()
	if display == nil {
		t.Fatal("patch tool missing Display")
	}
	if display.GetIcon() != toolsv1.ToolIcon_TOOL_ICON_EDIT || display.GetBadge() != "edit" ||
		display.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_DIFF || display.GetViewHint() != "patch_view" ||
		display.GetSubjectArg() != "path" || display.GetLineArg() != "offset" || display.GetLatestOnly() || display.GetCarriesTasks() {
		t.Errorf("patch Display = %+v", display)
	}

	todo := toolsByName["todo"]
	if todo == nil || todo.GetDisplay() == nil {
		t.Fatal("Listed omitted todo tool or Display")
	}
	if d := todo.GetDisplay(); d.GetViewKind() != toolsv1.ToolViewKind_TOOL_VIEW_KIND_TASK_LIST || !d.GetCarriesTasks() || !d.GetLatestOnly() {
		t.Errorf("todo Display = %+v, want TASK_LIST with carries_tasks and latest_only", d)
	}

	groupsByTitle := map[string]*toolsv1.Group{}
	for _, g := range resp.GetGroups() {
		groupsByTitle[g.GetTitle()] = g
	}

	files := groupsByTitle["Files"]
	if files == nil {
		t.Fatal("Listed omitted Files group")
	}
	if files.GetManagement() != toolsv1.GroupManagement_GROUP_MANAGEMENT_INLINE || files.GetLink() != nil ||
		files.GetManagedState() != "" || files.GetManagedNote() != "" {
		t.Errorf("Files management fields = management:%v link:%+v state:%q note:%q",
			files.GetManagement(), files.GetLink(), files.GetManagedState(), files.GetManagedNote())
	}
	refs := files.GetSectionRefs()
	if len(refs) != 3 || refs[0].GetKey() != "tools.files" || refs[0].GetTitle() != "Files" ||
		refs[1].GetKey() != "tools.checkpoints" || refs[1].GetTitle() != "Checkpoints" ||
		refs[2].GetKey() != "tools.unregistered" || refs[2].GetTitle() != "tools.unregistered" {
		t.Errorf("Files SectionRefs = %+v", refs)
	}

	terminal := groupsByTitle["Terminal"]
	if terminal == nil || terminal.GetLink() == nil {
		t.Fatal("Listed omitted Terminal group or Link")
	}
	if terminal.GetManagement() != toolsv1.GroupManagement_GROUP_MANAGEMENT_INLINE || terminal.GetLink().GetConfigSection() != "terminal" ||
		terminal.GetLink().GetResourceId() != "" || terminal.GetLink().GetLabel() != "Terminal" ||
		terminal.GetLink().GetGuidance() != "Open terminal settings in /sandbox." || terminal.GetLink().GetSlashCommand() != "sandbox" {
		t.Errorf("Terminal group = management:%v link:%+v", terminal.GetManagement(), terminal.GetLink())
	}

	github := groupsByTitle["github"]
	if github == nil || github.GetLink() == nil {
		t.Fatal("Listed omitted github group or Link")
	}
	if github.GetManagement() != toolsv1.GroupManagement_GROUP_MANAGEMENT_EXTERNAL ||
		github.GetManagedState() != "Server-managed" ||
		github.GetManagedNote() != "Tools from github are managed with /mcp tools github." ||
		github.GetLink().GetConfigSection() != "tools.mcp" ||
		github.GetLink().GetResourceId() != "github" || github.GetLink().GetLabel() != "Manage github" {
		t.Errorf("github group = %+v", github)
	}

	dirty := groupsByTitle["dirty"]
	if dirty == nil || dirty.GetLink() == nil {
		t.Fatal("Listed omitted dirty group or Link")
	}
	for name, value := range map[string]string{
		"managed_state": dirty.GetManagedState(),
		"managed_note":  dirty.GetManagedNote(),
		"link.label":    dirty.GetLink().GetLabel(),
		"link.guidance": dirty.GetLink().GetGuidance(),
	} {
		if strings.ContainsAny(value, "\x1b\x07\u202e") || safetext.StripTags(value) != value || strings.Contains(value, "pwn") {
			t.Errorf("dirty %s was not sanitized: %q", name, value)
		}
	}

	areaOnly := groupsByTitle["Area Only"]
	if areaOnly == nil || areaOnly.GetLink() == nil {
		t.Fatal("Listed omitted Area Only group or Link")
	}
	if link := areaOnly.GetLink(); link.GetConfigSection() != "custom.area" || link.GetResourceId() != "item-1" || link.GetLabel() != "Custom Area" {
		t.Errorf("Area Only Link = %+v, want the section's title as the label of a link that sets none", link)
	}
}

func TestListedLocalizesSectionsToolsAndLinks(t *testing.T) {
	nop := func(context.Context, *tools.Call) string { return "" }
	host, cfg := testHost(t, config.Sections{
		{Key: "tools.files", Parent: "tools", Title: "Files"},
		{Key: "terminal", Title: "Terminal"},
	}, testShelf{
		defs: []tools.Def{
			{
				Name:    "patch",
				Toolset: "files",
				Title:   "Patch file",
				About:   "Edit a file in place",
				Group:   "Files",
				Icon:    tools.IconEdit,
				Schema:  map[string]any{"description": "Apply edits."},
				Handler: nop,
			},
			{
				Name:    "terminal",
				Toolset: "terminal",
				Title:   "Terminal",
				Group:   "Terminal",
				Icon:    tools.IconShell,
				Schema:  map[string]any{"description": "Run commands."},
				Handler: nop,
			},
			{
				Name:    "mcp__github__ping",
				Toolset: "mcp-github",
				Title:   "github · Ping",
				Action:  "Ping",
				Group:   "github",
				Icon:    tools.IconServer,
				MCP:     "github",
				Schema:  map[string]any{"description": "Ping."},
				Handler: nop,
			},
		},
		groups: []tools.Group{
			{Title: "Files", Order: 10, Sections: []string{"tools.files"}},
			{
				Title: "Terminal",
				Order: 20,
				Link: &tools.GroupLink{
					ConfigSection: "terminal",
					Label:         "Terminal",
					Guidance:      "Open terminal settings in /sandbox.",
					SlashCommand:  "sandbox",
				},
			},
			{
				Title:        "github",
				Management:   tools.ManageExternal,
				ManagedState: "Server-managed",
				ManagedNote:  "Tools from github are managed with /mcp tools github.",
				Link: &tools.GroupLink{
					ConfigSection: "tools.mcp",
					ResourceID:    "github",
					Label:         "Manage github",
					Guidance:      "Choose the tools of MCP server github with /mcp tools github.",
					SlashCommand:  "mcp tools github",
				},
			},
		},
	})

	de := lang.New(lang.Known{ID: "de", Endonym: "Deutsch", English: "German"}, lang.Catalog{
		"tool:patch:title":                    {Text: "Datei patchen"},
		"tool:patch:about":                    {Text: "Bearbeitet eine Datei"},
		"section:tools.files:title":           {Text: "Dateien"},
		"section:terminal:title":              {Text: "Konsole"},
		"Open terminal settings in /sandbox.": {Text: "Konsoleneinstellungen in /sandbox oeffnen."},
		"Server-managed":                      {Text: "Vom Server verwaltet"},
		"Manage %s":                           {Text: "%s verwalten"},
		"Choose the tools of MCP server %s with /mcp tools %s.": {Text: "Werkzeuge des MCP-Servers %s mit /mcp tools %s auswaehlen."},
		"Tools from %s are managed with /mcp tools %s.":         {Text: "Werkzeuge von %s werden mit /mcp tools %s verwaltet."},
	})
	resp := Listed(lang.With(context.Background(), de), host, cfg, nil)

	// Each tool and group checked below has to be listed, so a listing that left one out cannot pass unchecked.
	seen := map[string]bool{}
	for _, tool := range resp.GetTools() {
		if tool.GetName() == "patch" {
			seen["tool patch"] = true
			if tool.GetTitle() != "Datei patchen" || tool.GetAbout() != "Bearbeitet eine Datei" {
				t.Errorf("localized patch = title:%q about:%q", tool.GetTitle(), tool.GetAbout())
			}
		}
	}
	for _, g := range resp.GetGroups() {
		seen["group "+g.GetTitle()] = true
		switch g.GetTitle() {
		case "Files":
			if len(g.GetSectionRefs()) != 1 || g.GetSectionRefs()[0].GetTitle() != "Dateien" {
				t.Errorf("localized Files SectionRefs = %+v", g.GetSectionRefs())
			}
		case "Terminal":
			if g.GetLink().GetLabel() != "Konsole" || g.GetLink().GetGuidance() != "Konsoleneinstellungen in /sandbox oeffnen." {
				t.Errorf("localized Terminal Link = %+v", g.GetLink())
			}
		case "github":
			if g.GetManagedState() != "Vom Server verwaltet" ||
				g.GetManagedNote() != "Werkzeuge von github werden mit /mcp tools github verwaltet." ||
				g.GetLink().GetLabel() != "github verwalten" ||
				g.GetLink().GetGuidance() != "Werkzeuge des MCP-Servers github mit /mcp tools github auswaehlen." {
				t.Errorf("localized github group = state:%q note:%q link:%+v", g.GetManagedState(), g.GetManagedNote(), g.GetLink())
			}
		}
	}
	for _, want := range []string{"tool patch", "group Files", "group Terminal", "group github"} {
		if !seen[want] {
			t.Errorf("Listed left out %s, so its localization went unchecked", want)
		}
	}
}
