package status

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// feeds reports a section a feature names for itself, with a title of its own, and a row in a standard section.
type feeds struct{}

func (feeds) Sections(context.Context, Ask) []Section {
	return []Section{{Name: "feeds", Title: "News feeds", Order: 500, Rows: []Row{{Label: "Feeds", Value: "3"}}},
		{Name: Chats, Rows: []Row{{Label: "Telegram", Value: "Connected"}}}}
}

// reporting returns a status host with the feeds registrant over a loaded settings folder with the default profile active.
func reporting(t *testing.T) (*Status, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	su := New(cfg)
	su.Register(feeds{})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return su, cfg
}

// names returns the names of sections, in order.
func names(sections []Section) []string {
	var out []string
	for _, section := range sections {
		out = append(out, section.Name)
	}
	return out
}

// TestReportFindsASectionByItsNameOrItsTitle verifies the section filter every report takes, StatusService.Report and /system
// alike: a standard section by its name or its title in any case, a section a feature names for itself by its name or by the title
// only the whole report shows, and nothing for a name no section has.
func TestReportFindsASectionByItsNameOrItsTitle(t *testing.T) {
	su, cfg := reporting(t)
	for typed, want := range map[string][]string{
		"chats":           {Chats},
		"Chat apps":       {Chats},
		"CHAT APPS":       {Chats},
		" This Computer ": {Computer},
		"feeds":           {"feeds"},
		"FEEDS":           {"feeds"},
		"News feeds":      {"feeds"},
		"news FEEDS":      {"feeds"},
		"no such part":    nil,
	} {
		report := su.Report(t.Context(), cfg, Full, Set, typed)
		if got := names(report.Sections); !slices.Equal(got, want) {
			t.Errorf("Report(%q) sections = %v, want %v", typed, got, want)
		}
	}
	if whole := names(su.Report(t.Context(), cfg, Full, Set, "").Sections); !slices.Contains(whole, "feeds") ||
		!slices.Contains(whole, Chats) || !slices.Contains(whole, Icebath) {
		t.Errorf("the whole report holds %v, want every section", whole)
	}
}

// TestTheIcebathSectionNamesTheProcessAsSystemToolsShowIt verifies the process name row: the title icebath gave this process when the
// system took it, and otherwise the name of the program.
func TestTheIcebathSectionNamesTheProcessAsSystemToolsShowIt(t *testing.T) {
	row := processName()
	name, taken := proc.Titled()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Base(program)
	if taken {
		want = name
	}
	if row.Label != "Process name" || row.Value != want {
		t.Fatalf("processName() = %+v, want the label Process name and %q", row, want)
	}
	su, cfg := reporting(t)
	for _, section := range su.Report(t.Context(), cfg, Full, Set, Icebath).Sections {
		if slices.ContainsFunc(section.Rows, func(row Row) bool { return row.Label == "Process name" && row.Value == want }) {
			return
		}
	}
	t.Fatalf("the icebath section has no Process name row of %q", want)
}
