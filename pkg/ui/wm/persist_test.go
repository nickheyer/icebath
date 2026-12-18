package wm

import (
	"slices"
	"testing"
)

func TestRestoreWorkspacePreservesGroupKeysOrderAndFocus(t *testing.T) {
	m := New()
	m.SetSize(120, 40)
	ws, _ := m.AddWorkspace("1")

	cards := map[string]*recordingCard{
		"a": {key: "a"},
		"b": {key: "b"},
		"c": {key: "c"},
		"d": {key: "d"},
	}
	layout := WorkspaceLayout{
		ID:    "1",
		Tiles: []TileLayout{{Key: "TABS 2"}, {Key: "TABS 1"}},
		Groups: map[string][]string{
			"TABS 2": {"a", "b"},
			"TABS 1": {"c", "d"},
		},
		Focus: "TABS 1",
	}

	m.RestoreWorkspace(ws, layout, func(key string) Card { return cards[key] })

	if len(ws.tiles) != 2 {
		t.Fatalf("restored tile count = %d, want 2", len(ws.tiles))
	}
	if ws.tiles[0].key() != "TABS 2" || ws.tiles[1].key() != "TABS 1" {
		t.Fatalf("tile order = [%q, %q], want [TABS 2, TABS 1]", ws.tiles[0].key(), ws.tiles[1].key())
	}
	g2, ok := ws.tiles[0].card.(*Tabs)
	if !ok || !slices.Equal(tabKeys(g2), []string{"a", "b"}) {
		t.Fatalf("first group = %T %v, want TABS 2 [a b]", ws.tiles[0].card, tabKeys(g2))
	}
	g1, ok := ws.tiles[1].card.(*Tabs)
	if !ok || !slices.Equal(tabKeys(g1), []string{"c", "d"}) {
		t.Fatalf("second group = %T %v, want TABS 1 [c d]", ws.tiles[1].card, tabKeys(g1))
	}
	if ws.focus == nil || ws.focus.card != g1 {
		t.Fatalf("focus = %v, want TABS 1 holding [c d]", ws.focus)
	}

	next := m.newGroup(&recordingCard{key: "e"})
	if got := next.Key(); got != "TABS 3" {
		t.Fatalf("next group key = %q, want TABS 3", got)
	}
}

func TestRestoreWorkspaceAvoidsExistingGroupTitleCollision(t *testing.T) {
	m := New()
	m.SetSize(120, 40)
	ws1, _ := m.AddWorkspace("1")
	live1 := &recordingCard{key: "live-1"}
	live2 := &recordingCard{key: "live-2"}
	m.Open(ws1, live1)
	m.Focus(live1)
	m.OpenTab(live2)
	if len(ws1.tiles) != 1 || ws1.tiles[0].key() != "TABS 1" {
		t.Fatalf("expected existing group TABS 1 on workspace 1, got %v", ws1.tiles)
	}

	ws2, _ := m.AddWorkspace("2")
	restoredCards := map[string]*recordingCard{
		"r1": {key: "r1"},
		"r2": {key: "r2"},
	}
	layout := WorkspaceLayout{
		ID:     "2",
		Tiles:  []TileLayout{{Key: "TABS 1"}},
		Groups: map[string][]string{"TABS 1": {"r1", "r2"}},
		Focus:  "TABS 1",
	}

	m.RestoreWorkspace(ws2, layout, func(key string) Card { return restoredCards[key] })

	if len(ws2.tiles) != 1 {
		t.Fatalf("workspace 2 tiles = %d, want 1", len(ws2.tiles))
	}
	g, ok := ws2.tiles[0].card.(*Tabs)
	if !ok {
		t.Fatalf("workspace 2 tile = %T, want *Tabs", ws2.tiles[0].card)
	}
	if g.Key() == "TABS 1" {
		t.Fatalf("restored group reused conflicting key %q", g.Key())
	}
	if !slices.Equal(tabKeys(g), []string{"r1", "r2"}) {
		t.Fatalf("restored group tabs = %v, want [r1 r2]", tabKeys(g))
	}
	if ws1.tiles[0].key() != "TABS 1" {
		t.Fatalf("workspace 1 group key changed to %q", ws1.tiles[0].key())
	}
	if ws2.focus == nil || ws2.focus.card != g {
		t.Fatalf("workspace 2 focus = %v, want restored group %q", ws2.focus, g.Title())
	}
}

func TestRestoreWorkspaceDissolvesSingleTabGroupAndKeepsSavedReferences(t *testing.T) {
	m := New()
	m.SetSize(120, 40)
	ws, _ := m.AddWorkspace("1")

	only := &recordingCard{key: "only"}
	other := &recordingCard{key: "other"}
	layout := WorkspaceLayout{
		ID:     "1",
		Mode:   "dwindle",
		Tiles:  []TileLayout{{Key: "other"}, {Key: "TABS 1"}},
		Groups: map[string][]string{"TABS 1": {"only", "missing"}},
		Tree: &SplitLayout{
			Vertical: true,
			Ratio:    0.5,
			A:        &SplitLayout{Key: "other"},
			B:        &SplitLayout{Key: "TABS 1"},
		},
		Focus: "TABS 1",
	}

	m.RestoreWorkspace(ws, layout, func(key string) Card {
		switch key {
		case "only":
			return only
		case "other":
			return other
		default:
			return nil
		}
	})

	if len(ws.tiles) != 2 {
		t.Fatalf("tiles = %d, want 2", len(ws.tiles))
	}
	if ws.focus == nil || ws.focus.card != only {
		t.Fatalf("focus = %v, want dissolved card 'only'", ws.focus)
	}
	if ws.tree == nil || ws.tree.a == nil || ws.tree.b == nil ||
		ws.tree.a.leaf == nil || ws.tree.a.leaf.card != other ||
		ws.tree.b.leaf == nil || ws.tree.b.leaf.card != only {
		t.Fatalf("dwindle tree did not place dissolved group card at saved leaf: %+v", ws.tree)
	}
}

func TestRestoreWorkspaceDwindleRebuildsTwoGroupsAtSavedPlaces(t *testing.T) {
	m := New()
	m.SetSize(120, 40)
	ws, _ := m.AddWorkspace("1")

	cards := map[string]*recordingCard{
		"a": {key: "a"},
		"b": {key: "b"},
		"c": {key: "c"},
		"d": {key: "d"},
	}
	layout := WorkspaceLayout{
		ID:    "1",
		Mode:  "dwindle",
		Tiles: []TileLayout{{Key: "TABS 2"}, {Key: "TABS 1"}},
		Groups: map[string][]string{
			"TABS 2": {"a", "b"},
			"TABS 1": {"c", "d"},
		},
		Tree: &SplitLayout{
			Vertical: true,
			Ratio:    0.6,
			A:        &SplitLayout{Key: "TABS 2"},
			B:        &SplitLayout{Key: "TABS 1"},
		},
		Focus: "TABS 2",
	}

	m.RestoreWorkspace(ws, layout, func(key string) Card { return cards[key] })

	if ws.mode != Dwindle || ws.tree == nil || ws.tree.a == nil || ws.tree.b == nil {
		t.Fatalf("expected dwindle split tree, got mode=%v tree=%+v", ws.mode, ws.tree)
	}
	if ws.tree.a.leaf == nil || ws.tree.a.leaf.key() != "TABS 2" {
		t.Fatalf("tree.A leaf = %v, want TABS 2", ws.tree.a.leaf)
	}
	if ws.tree.b.leaf == nil || ws.tree.b.leaf.key() != "TABS 1" {
		t.Fatalf("tree.B leaf = %v, want TABS 1", ws.tree.b.leaf)
	}
}

func tabKeys(g *Tabs) []string {
	if g == nil {
		return nil
	}
	out := make([]string, len(g.cards))
	for i, c := range g.cards {
		out[i] = keyOf(c)
	}
	return out
}

func TestJoinTabFlattensTabGroupIntoNeighbor(t *testing.T) {
	m := New()
	m.SetSize(120, 40)
	ws, _ := m.AddWorkspace("1")

	a := &recordingCard{key: "a"}
	b := &recordingCard{key: "b"}
	c := &recordingCard{key: "c"}
	m.Open(ws, a)
	m.Focus(a)
	m.OpenTab(b)
	m.Open(ws, c)
	// Focus the two-tab group [a, b] with tab "a" active, then join it into neighbor "c".
	m.Focus(a)
	m.JoinTab()

	if len(ws.tiles) != 1 {
		t.Fatalf("tiles after JoinTab = %d, want 1", len(ws.tiles))
	}
	g, ok := ws.tiles[0].card.(*Tabs)
	if !ok {
		t.Fatalf("remaining tile = %T, want *Tabs", ws.tiles[0].card)
	}
	if len(g.cards) != 3 {
		t.Fatalf("tab count = %d (%v), want 3", len(g.cards), tabKeys(g))
	}
	for i, tab := range g.cards {
		if _, nested := tab.(*Tabs); nested {
			t.Fatalf("tab %d is a nested *Tabs", i)
		}
	}
	if active, _ := g.Active(); active != a {
		t.Fatalf("active tab = %v, want a", active)
	}
	if !slices.Equal(tabKeys(g), []string{"c", "a", "b"}) {
		t.Fatalf("tab keys = %v, want [c a b]", tabKeys(g))
	}
	saved := m.Layout()
	if len(saved.Workspaces) != 1 {
		t.Fatalf("saved workspaces = %d, want 1", len(saved.Workspaces))
	}
	got := saved.Workspaces[0].Groups[g.Key()]
	if !slices.Equal(got, []string{"c", "a", "b"}) {
		t.Fatalf("saved Groups[%q] = %v, want [c a b]", g.Key(), got)
	}
}
