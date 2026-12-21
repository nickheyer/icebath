package tips

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/surface"
)

type stubCommands []slash.Command

func (s stubCommands) Commands(*config.Config) []slash.Command { return s }

func tipKeys(list []Tip) []string {
	out := make([]string, len(list))
	for i, tip := range list {
		out[i] = tip.Key
	}
	return out
}

func TestCatalogPositionalKeysAndCommands(t *testing.T) {
	all := All()
	if len(all) != 64 {
		t.Fatalf("len(All()) = %d, want 64", len(all))
	}

	anchors := map[string]string{
		"tips.t001": "/background ",
		"tips.t011": "/checkpoints ",
		"tips.t026": "/verbose cycles ",
		"tips.t027": "/verbose focus ",
		"tips.t028": "/detail ",
		"tips.t029": "/statusbar ",
		"tips.t030": "/style ",
		"tips.t031": "/theme ",
		"tips.t032": "/palette ",
		"tips.t033": "/keys ",
		"tips.t034": "/mouse ",
		"tips.t035": "/suspend ",
		"tips.t036": "/redraw ",
		"tips.t042": "Start a line with ! ",
		"tips.t043": "Type @ ",
		"tips.t044": "Paste an image ",
		"tips.t058": "/snapshots ",
		"tips.t064": "/moa ",
	}

	byKey := make(map[string]Tip, len(all))
	for i, tip := range all {
		wantKey := fmt.Sprintf("tips.t%03d", i+1)
		if tip.Key != wantKey {
			t.Errorf("All()[%d].Key = %q, want %q", i, tip.Key, wantKey)
		}
		if strings.TrimSpace(tip.Text) == "" {
			t.Errorf("All()[%d] (%s) has empty text", i, tip.Key)
		}
		// A tip that names no command and no client feature would be given to every caller whatever its client can do.
		if len(tip.Commands) == 0 && len(tip.Needs) == 0 {
			t.Errorf("All()[%d] (%s) names no slash command and no client feature", i, tip.Key)
		}
		byKey[tip.Key] = tip
	}

	for key, prefix := range anchors {
		tip, ok := byKey[key]
		if !ok {
			t.Fatalf("missing catalog key %s", key)
		}
		if !strings.HasPrefix(tip.Text, prefix) {
			t.Errorf("%s text = %q, want prefix %q", key, tip.Text, prefix)
		}
	}

	// The commands of a tip are read from its text: each once, and never a word after the command.
	if got := byKey["tips.t007"].Commands; !slices.Equal(got, []string{"undo"}) {
		t.Errorf("tips.t007 Commands = %v, want [undo]", got)
	}
	if got := byKey["tips.t030"].Commands; !slices.Equal(got, []string{"style"}) {
		t.Errorf("tips.t030 Commands = %v, want [style]", got)
	}
	if got := byKey["tips.t042"]; len(got.Commands) != 0 || !slices.Equal(got.Needs, []string{ShellLines}) {
		t.Errorf("tips.t042 = commands %v needs %v, want no command and [%s]", got.Commands, got.Needs, ShellLines)
	}

	placeholders := Placeholders()
	if len(placeholders) != 12 {
		t.Fatalf("len(Placeholders()) = %d, want 12", len(placeholders))
	}
	for i, p := range placeholders {
		wantKey := fmt.Sprintf("tips.placeholder.p%02d", i+1)
		if p.Key != wantKey {
			t.Errorf("Placeholders()[%d].Key = %q, want %q", i, p.Key, wantKey)
		}
		if strings.TrimSpace(p.Text) == "" {
			t.Errorf("Placeholders()[%d] (%s) has empty text", i, p.Key)
		}
	}
}

// TestForGivesOnlyTipsTheCallerCanActOn pins the one rule: a tip is given when the caller is offered every command it names and
// declared every client feature it is about.
func TestForGivesOnlyTipsTheCallerCanActOn(t *testing.T) {
	registry := &slash.Registry{}
	registry.Register(stubCommands{
		{Name: "background"},
		{Name: "verbose", ChatGate: "gateway.progress_command"},
		{Name: "checkpoints", LocalOnly: true},
		{Name: "handoff"},
		{Name: "redraw", LocalOnly: true, UiAction: slash.ClientAction("redraw")},
		{Name: "palette", LocalOnly: true, UiAction: slash.ClientAction("palette")},
	})
	terminal := surface.Client{Surface: surface.TUI, Kind: surface.TUI,
		Features: []string{slash.ActionFeature("redraw"), slash.ActionFeature("palette"), ShellLines}}
	web := surface.Client{Surface: surface.Web, Kind: surface.Webapp, Features: []string{slash.ActionFeature("palette"), Mentions}}
	chat := surface.Client{Surface: "telegram"}

	cases := []struct {
		name   string
		client surface.Client
		want   []string
	}{
		// background, checkpoints, verbose (both), palette, redraw, the ! line and handoff.
		{"terminal", terminal, []string{"tips.t001", "tips.t011", "tips.t026", "tips.t027", "tips.t032", "tips.t036", "tips.t042", "tips.t063"}},
		// No redraw and no ! line, which this client did not declare, and the @ tip it did declare.
		{"web", web, []string{"tips.t001", "tips.t011", "tips.t026", "tips.t027", "tips.t032", "tips.t043", "tips.t063"}},
		// A chat app is offered neither a local command nor a chat command whose setting is off, and no tip marked local.
		{"chat", chat, []string{"tips.t001"}},
		// A client that declared nothing is offered no client action.
		{"undeclared web", surface.Client{Surface: surface.Web}, []string{"tips.t001", "tips.t011", "tips.t026", "tips.t027", "tips.t063"}},
	}
	for _, tc := range cases {
		if got := tipKeys(For(registry, nil, tc.client)); !slices.Equal(got, tc.want) {
			t.Errorf("For(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// A caller that names no surface asks about no client in particular.
	if got := For(registry, nil, surface.Client{}); len(got) != len(All()) {
		t.Errorf("For(no surface) returned %d tips, want all %d", len(got), len(All()))
	}
	// A tip whose command is not registered at all is given to nobody who names a surface.
	if got := tipKeys(For(&slash.Registry{}, nil, terminal)); !slices.Equal(got, []string{"tips.t042"}) {
		t.Errorf("For(empty registry) = %v, want only the tip that names no command", got)
	}
}

func TestRandom(t *testing.T) {
	if got, ok := Random(nil); ok || got.Key != "" {
		t.Errorf("Random(nil) = (%+v, %v), want zero value and false", got, ok)
	}
	only := Tip{Key: "tips.t001", Text: "example"}
	if got, ok := Random([]Tip{only}); !ok || got.Key != only.Key {
		t.Errorf("Random([only]) = (%+v, %v), want (%+v, true)", got, ok, only)
	}
	all := All()
	got, ok := Random(all)
	if !ok || !slices.Contains(tipKeys(all), got.Key) {
		t.Errorf("Random(All()) = (%+v, %v), want an entry from All()", got, ok)
	}
}
