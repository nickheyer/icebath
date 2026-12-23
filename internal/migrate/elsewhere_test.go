package migrate

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
)

// TestABotExportFromElsewhereNamesNoFolderOfThisComputer verifies that a bot export a caller elsewhere pastes imports a skill that lists
// both a folder and instructions from its instructions alone, leaves out one that is only a folder, and that a caller on this computer
// still imports the folder; and that Located names the path of every item that would read or write outside the profile.
func TestABotExportFromElsewhereNamesNoFolderOfThisComputer(t *testing.T) {
	bots := []Bot{{Name: "Helper", From: "export", Skills: []BotSkill{
		{Name: "Written", Instructions: "Do the thing.", Folder: "/srv/other/written"},
		{Name: "Folded", Folder: "/srv/other/folded"},
	}}}
	skills := func(setup Setup) map[string]Skill {
		out := map[string]Skill{}
		for _, thing := range setup.Things {
			if skill, ok := thing.Value.(Skill); ok {
				out[skill.Name] = skill
			}
		}
		return out
	}
	far := BotThings("Bots", "bots", bots, Ask{Elsewhere: true})
	got := skills(far)
	if written, ok := got["written"]; !ok || written.Folder != "" || !strings.Contains(written.Files["SKILL.md"], "Do the thing.") {
		t.Errorf("skill with instructions from elsewhere = %+v (found %t), want it from its instructions with no folder", written, ok)
	}
	if folded, ok := got["folded"]; ok {
		t.Errorf("skill that is only a folder from elsewhere = %+v, want it left out", folded)
	}
	if !strings.Contains(strings.Join(far.Left, "\n"), "/srv/other/folded") {
		t.Errorf("Left from elsewhere = %q, want the folder skill named", far.Left)
	}
	near := skills(BotThings("Bots", "bots", bots, Ask{}))
	if near["written"].Folder != "/srv/other/written" || near["folded"].Folder != "/srv/other/folded" {
		t.Errorf("skills on this computer = %+v, want both copied from their folders", near)
	}
	for _, tc := range []struct {
		value Value
		want  string
	}{
		{Skill{Name: "s", Folder: "/srv/skill"}, "/srv/skill"},
		{Skill{Name: "s", Files: map[string]string{"a": "b"}}, ""},
		{Sessions{Importer: "x", Paths: []string{"/srv/a.jsonl"}}, "/srv/a.jsonl"},
		{Sessions{Importer: "x", Paths: []string{"", "/srv/b.jsonl"}}, "/srv/b.jsonl"},
		{Sessions{Importer: "x"}, ""},
		{Instructions{Name: "AGENTS.md"}, ""},
		{Identity{Name: "n", Text: "t"}, ""},
		{File{Name: "notes.md", Data: []byte("x")}, ""},
		{Server{Name: "s", Command: "run", Cwd: "/srv/tool"}, ""},
		{Job{Name: "j", Prompt: "p", Schedule: "30m", Workdir: "/srv/work"}, ""},
		{Instructions{Folder: "/srv/project", Name: "AGENTS.md"}, "/srv/project"},
		{Memory{Entries: []string{"fact"}}, ""},
	} {
		if got := Located(tc.value); got != tc.want {
			t.Errorf("Located(%#v) = %q, want %q", tc.value, got, tc.want)
		}
	}
}

// TestAnImportFromElsewhereLandsNothingThatNamesAFolderOfThisComputer verifies, for every kind of item a pasted export can carry, that
// an import by a caller elsewhere lands what the export carries whole (a memory, a skill given by its files, a tool server, a scheduled
// job, a setting, a hook) and neither plans nor lands what names a folder or file of this computer (a skill folder, session files, an
// instruction file for a project folder), while an import by a caller on this computer lands every one.
func TestAnImportFromElsewhereLandsNothingThatNamesAFolderOfThisComputer(t *testing.T) {
	cfg := testMigrateConfig(t)
	if err := cfg.Change(migrateconfig.Snapshot, false); err != nil {
		t.Fatal(err)
	}
	m := New(cfg, nil, nil)
	things := []Thing{
		{Key: "memory/notes", Title: "Notes", Value: Memory{Entries: []string{"a fact"}}},
		{Key: "skill/written", Title: "Skill written", Value: Skill{Name: "written", Files: map[string]string{"SKILL.md": "# Written\n"}}},
		{Key: "server/tool", Title: "MCP server tool", Value: Server{Name: "tool", URL: "https://tools.example/mcp"}},
		{Key: "job/daily", Title: "Routine daily", Value: Job{Name: "daily", Prompt: "Report.", Schedule: "0 8 * * *"}},
		{Key: "setting/agent.max_turns", Title: "Max steps", Value: Setting{Key: "agent.max_turns", Value: 40}},
		{Key: "hook/check", Title: "Hook check", Value: Hook{Event: "pre_tool_call", Command: "check"}},
		{Key: "skill/folded", Title: "Skill folded", Value: Skill{Name: "folded", Folder: "/srv/elsewhere/folded"}},
		{Key: "sessions/all", Title: "Sessions", Value: Sessions{Importer: "other", Paths: []string{"/srv/elsewhere/a.jsonl"}}},
		{Key: "instructions/project", Title: "AGENTS.md", Value: Instructions{Folder: "/srv/elsewhere/project", Name: "AGENTS.md", Text: "Rules."}},
	}
	m.Register(Sources{{Name: "pasted", Title: "Pasted app", Pasted: true, Find: func(*config.Config) []Place { return nil },
		Read: func(context.Context, *config.Config, Place, Ask) (Setup, error) { return Setup{Things: things}, nil }}})
	planned, landed := map[Kind]int{}, map[Kind]int{}
	var landers Landers
	for _, info := range Kinds() {
		if info.ID == (File{}).Kind() {
			continue
		}
		landers = append(landers, Lander{Kind: info.ID,
			Plan: func(_ context.Context, _ *config.Config, thing Thing) Fit {
				planned[thing.Kind()]++
				return Fit{State: Fresh, Does: "Adds " + thing.Title}
			},
			Land: func(_ context.Context, _ *config.Config, thing Thing, _ Settle) (Landed, error) {
				landed[thing.Kind()]++
				return Landed{Did: Added, Name: thing.Key, Said: "Added " + thing.Title}, nil
			}})
	}
	m.Register(landers)
	local := map[Kind]bool{(Skill{}).Kind(): true, (Sessions{}).Kind(): true, (Instructions{}).Kind(): true}

	if _, err := m.Apply(t.Context(), cfg, Ask{Source: "pasted", Text: "the export", Elsewhere: true, Keys: true}, "", nil); err != nil {
		t.Fatalf("Apply from elsewhere = %v", err)
	}
	for _, thing := range things {
		kind := thing.Kind()
		want := 1
		if Located(thing.Value) != "" {
			want = 0
		}
		if kind == (Skill{}).Kind() {
			// One skill is given by its files, the other by a folder of this computer.
			want = 1
		}
		if planned[kind] != want || landed[kind] != want {
			t.Errorf("%s from elsewhere planned %d times and landed %d times, want %d", kind, planned[kind], landed[kind], want)
		}
	}
	clear(planned)
	clear(landed)
	// The record holds what came; a caller on this computer brings the rest.
	if _, err := m.Apply(t.Context(), cfg, Ask{Source: "pasted", Text: "the export", Keys: true}, "", nil); err != nil {
		t.Fatalf("Apply on this computer = %v", err)
	}
	for kind := range local {
		if landed[kind] != 1 {
			t.Errorf("%s on this computer landed %d times, want once", kind, landed[kind])
		}
	}
}
