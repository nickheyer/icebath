package app

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
)

// The settings screen keeps what the terminal app and the command line honor, and drops a section once nothing it holds is for them and
// no kept section sits under it or folds into it, however deep the sections for other clients nest.
func TestOursDropsSectionsOnlyOtherClientsUse(t *testing.T) {
	desktop, webapp := []string{config.ClientDesktop}, []string{config.ClientWebapp}
	sections := []*configv1.Section{
		{Key: "desk", Clients: desktop},
		{Key: "desk.sub", Parent: "desk", Clients: desktop},
		{Key: "desk.sub.leaf", Parent: "desk.sub", Clients: desktop},
		{Key: "mixed"},
		{Key: "tree"},
		{Key: "tree.leaf", Parent: "tree", Clients: webapp},
		{Key: "tree.leaf.kept", Parent: "tree.leaf"},
		{Key: "folded", Clients: desktop},
		{Key: "extra", Into: "folded"},
		{Key: "empty"},
		{Key: "terminal", Clients: []string{config.ClientTUI}},
		{Key: "line", Clients: []string{config.ClientCLI}},
	}
	settings := []*configv1.Setting{
		{Key: "desk.sub.leaf.size", Section: "desk.sub.leaf", Clients: desktop},
		{Key: "mixed.size", Section: "mixed", Clients: desktop},
		{Key: "tree.leaf.size", Section: "tree.leaf", Clients: webapp},
		{Key: "tree.leaf.kept.flag", Section: "tree.leaf.kept"},
		{Key: "extra.flag", Section: "extra"},
		{Key: "terminal.flag", Section: "terminal"},
		{Key: "line.flag", Section: "line"},
		{Key: "line.table", Section: "line", Entry: &configv1.Entry{Fields: []*configv1.Setting{
			{Key: "name"},
			{Key: "glyph", Clients: desktop},
		}}},
	}
	keptSections, keptSettings := ours(sections, settings)
	var keys []string
	for _, section := range keptSections {
		keys = append(keys, section.GetKey())
	}
	if want := []string{"tree", "tree.leaf", "tree.leaf.kept", "folded", "extra", "empty", "terminal", "line"}; !slices.Equal(keys, want) {
		t.Errorf("kept sections = %v, want %v", keys, want)
	}
	keys = nil
	for _, setting := range keptSettings {
		keys = append(keys, setting.GetKey())
	}
	if want := []string{"tree.leaf.kept.flag", "extra.flag", "terminal.flag", "line.flag", "line.table"}; !slices.Equal(keys, want) {
		t.Errorf("kept settings = %v, want %v", keys, want)
	}
	if fields := keptSettings[len(keptSettings)-1].GetEntry().GetFields(); len(fields) != 1 || fields[0].GetKey() != "name" {
		t.Errorf("kept entry fields = %v, want only name", fields)
	}
}
