package wm

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// Layout stores persisted window manager preferences, workspace state, recent commands, and silenced flag.
type Layout struct {
	Ratio float64 `json:"ratio,omitempty"`
	Mode  string  `json:"mode,omitempty"`
	Main  int     `json:"main,omitempty"`
	// Active is the active workspace index.
	Active int `json:"active,omitempty"`
	// Recent lists recently executed command IDs, newest first.
	Recent []string `json:"recent,omitempty"`
	// Silenced suppresses toast popups when true.
	Silenced   bool              `json:"silenced,omitempty"`
	Workspaces []WorkspaceLayout `json:"workspaces,omitempty"`
}

// Preferences returns a copy of Layout containing only global settings (excluding workspaces).
func (l Layout) Preferences() Layout {
	return Layout{Ratio: l.Ratio, Mode: l.Mode, Main: l.Main, Recent: slices.Clone(l.Recent), Silenced: l.Silenced}
}

// WorkspaceLayout stores persisted layout, tiles, floats, dwindle tree, focus, zoom, groups, and card state for a workspace.
type WorkspaceLayout struct {
	ID     string        `json:"id"`
	Mode   string        `json:"mode,omitempty"`
	Ratio  float64       `json:"ratio,omitempty"`
	Main   int           `json:"main,omitempty"`
	Tiles  []TileLayout  `json:"tiles,omitempty"`
	Floats []FloatLayout `json:"floats,omitempty"`
	Tree   *SplitLayout  `json:"tree,omitempty"`
	Focus  string        `json:"focus,omitempty"`
	Zoom   string        `json:"zoom,omitempty"`
	// Groups maps each tab group's key to its ordered tab card keys.
	Groups map[string][]string `json:"groups,omitempty"`
	// Cards stores persisted JSON state keyed by card key, including tabs inside groups.
	Cards map[string]json.RawMessage `json:"cards,omitempty"`
}

// TileLayout stores a tiled card's key and stack weight.
type TileLayout struct {
	Key    string  `json:"key"`
	Weight float64 `json:"weight,omitempty"`
}

// FloatLayout stores a floating card's key and resting frame box.
type FloatLayout struct {
	Key string `json:"key"`
	Box Box    `json:"box"`
}

// SplitLayout represents a persisted dwindle split tree node.
type SplitLayout struct {
	Key      string       `json:"key,omitempty"`
	Vertical bool         `json:"vertical,omitempty"`
	Ratio    float64      `json:"ratio,omitempty"`
	A        *SplitLayout `json:"a,omitempty"`
	B        *SplitLayout `json:"b,omitempty"`
}

// Layout captures the current window manager state for persistence.
func (m *Model) Layout() Layout {
	l := Layout{Ratio: m.Ratio(), Mode: m.mode.String(), Main: m.main, Active: m.active, Recent: slices.Clone(m.recent), Silenced: m.silenced}
	if ws := m.Active(); ws != nil {
		l.Mode = ws.mode.String()
		l.Main = ws.MainCount()
	}
	for _, ws := range m.spaces {
		l.Workspaces = append(l.Workspaces, m.layoutOf(ws))
	}
	return l
}

// layoutOf serializes non-closing windows, tab groups, and Stateful card states in ws.
func (m *Model) layoutOf(ws *Workspace) WorkspaceLayout {
	l := WorkspaceLayout{ID: ws.ID, Mode: ws.mode.String(), Ratio: ws.ratio, Main: ws.MainCount()}
	for _, e := range ws.tiles {
		if !e.closing {
			l.Tiles = append(l.Tiles, TileLayout{Key: e.key(), Weight: e.weight})
		}
	}
	for _, e := range ws.floats {
		if !e.closing {
			l.Floats = append(l.Floats, FloatLayout{Key: e.key(), Box: e.fbox})
		}
	}
	if ws.mode == Dwindle {
		l.Tree = splitOf(ws.tree)
	}
	if ws.focus != nil && !ws.focus.closing {
		l.Focus = ws.focus.key()
	}
	if ws.zoom != nil && !ws.zoom.closing {
		l.Zoom = ws.zoom.key()
	}
	for _, e := range ws.entries() {
		if e.closing {
			continue
		}
		kept := []Card{e.card}
		if g, grouped := e.card.(*Tabs); grouped {
			if l.Groups == nil {
				l.Groups = map[string][]string{}
			}
			for _, c := range g.cards {
				l.Groups[e.key()] = append(l.Groups[e.key()], keyOf(c))
			}
			kept = append(kept, g.cards...)
		}
		for _, c := range kept {
			s, ok := c.(Stateful)
			if !ok {
				continue
			}
			raw, err := json.Marshal(s.State())
			if err != nil {
				continue
			}
			if l.Cards == nil {
				l.Cards = map[string]json.RawMessage{}
			}
			l.Cards[keyOf(c)] = raw
		}
	}
	return l
}

// Rekeyed returns a copy of WorkspaceLayout with ID id and card keys transformed by rename, dropping keys mapped to "".
func (l WorkspaceLayout) Rekeyed(id string, rename func(key string) string) WorkspaceLayout {
	out := WorkspaceLayout{ID: id, Mode: l.Mode, Ratio: l.Ratio, Main: l.Main}
	claimed := map[string]bool{}
	inGroup := map[string]bool{}
	groupOfMember := map[string]string{}
	dissolved := map[string]string{}
	for _, key := range slices.Sorted(maps.Keys(l.Groups)) {
		var kept []string
		for _, tab := range l.Groups[key] {
			if renamed := rename(tab); renamed != "" && !claimed[renamed] {
				claimed[renamed] = true
				kept = append(kept, renamed)
			}
		}
		switch len(kept) {
		case 0:
			continue
		case 1:
			dissolved[key] = kept[0]
		default:
			if out.Groups == nil {
				out.Groups = map[string][]string{}
			}
			out.Groups[key] = kept
			for _, member := range kept {
				inGroup[member] = true
				groupOfMember[member] = key
			}
		}
	}
	entryName := func(key string) string {
		if _, grouped := l.Groups[key]; grouped {
			if single, ok := dissolved[key]; ok {
				return single
			}
			if _, kept := out.Groups[key]; kept {
				return key
			}
			return ""
		}
		renamed := rename(key)
		if renamed == "" || inGroup[renamed] {
			return ""
		}
		return renamed
	}
	targetName := func(key string) string {
		if _, grouped := l.Groups[key]; grouped {
			return entryName(key)
		}
		renamed := rename(key)
		if group, ok := groupOfMember[renamed]; ok {
			return group
		}
		return renamed
	}
	seen := map[string]bool{}
	for _, t := range l.Tiles {
		if key := entryName(t.Key); key != "" && !seen[key] {
			seen[key] = true
			out.Tiles = append(out.Tiles, TileLayout{Key: key, Weight: t.Weight})
		}
	}
	for _, f := range l.Floats {
		if key := entryName(f.Key); key != "" && !seen[key] {
			seen[key] = true
			out.Floats = append(out.Floats, FloatLayout{Key: key, Box: f.Box})
		}
	}
	out.Tree = l.Tree.rekeyed(entryName)
	if l.Focus != "" {
		out.Focus = targetName(l.Focus)
	}
	if l.Zoom != "" {
		out.Zoom = targetName(l.Zoom)
	}
	for _, key := range slices.Sorted(maps.Keys(l.Cards)) {
		raw := l.Cards[key]
		if members, grouped := out.Groups[key]; grouped {
			var st tabsState
			if json.Unmarshal(raw, &st) == nil {
				st.Tab = rename(st.Tab)
				if st.Tab != "" && !slices.Contains(members, st.Tab) {
					st.Tab = members[0]
				}
				if again, err := json.Marshal(st); err == nil {
					raw = again
				}
			}
			if out.Cards == nil {
				out.Cards = map[string]json.RawMessage{}
			}
			out.Cards[key] = raw
			continue
		}
		if _, wasGroup := l.Groups[key]; wasGroup {
			continue
		}
		renamed := rename(key)
		if renamed == "" {
			continue
		}
		if out.Cards == nil {
			out.Cards = map[string]json.RawMessage{}
		}
		if _, exists := out.Cards[renamed]; exists && key != renamed {
			continue
		}
		out.Cards[renamed] = raw
	}
	return out
}

// unrestored displays a warning toast when a card's saved state fails to restore.
func (m *Model) unrestored(c Card, err error) tea.Cmd {
	return m.Toast(lang.T("%s reopened without its saved state: %s", strings.TrimSpace(c.Title()), lang.Error(err)), Warn, 0)
}

// rekeyed maps leaf keys through rename and collapses empty split branches.
func (n *SplitLayout) rekeyed(rename func(key string) string) *SplitLayout {
	if n == nil {
		return nil
	}
	if n.A == nil && n.B == nil {
		key := rename(n.Key)
		if key == "" {
			return nil
		}
		return &SplitLayout{Key: key}
	}
	a, b := n.A.rekeyed(rename), n.B.rekeyed(rename)
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &SplitLayout{Vertical: n.Vertical, Ratio: n.Ratio, A: a, B: b}
}

// splitOf converts a runtime dwindle node tree to its persisted SplitLayout form.
func splitOf(n *node) *SplitLayout {
	if n == nil {
		return nil
	}
	if n.leaf != nil {
		return &SplitLayout{Key: n.leaf.key()}
	}
	return &SplitLayout{Vertical: n.vertical, Ratio: n.ratio, A: splitOf(n.a), B: splitOf(n.b)}
}

// treeOf reconstructs a dwindle node tree from persisted SplitLayout, collapsing missing or duplicate leaves.
func treeOf(l *SplitLayout, tiles map[string]*entry, seen map[*entry]bool) *node {
	if l == nil {
		return nil
	}
	if l.A == nil && l.B == nil {
		e := tiles[l.Key]
		if e == nil || seen[e] {
			return nil
		}
		seen[e] = true
		return &node{leaf: e, ratio: 0.5}
	}
	a, b := treeOf(l.A, tiles, seen), treeOf(l.B, tiles, seen)
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	n := &node{a: a, b: b, vertical: l.Vertical, ratio: clampSplit(l.Ratio)}
	a.parent, b.parent = n, n
	return n
}

// Restore applies persisted global layout defaults, recent commands, and silenced state to the manager and open workspaces.
func (m *Model) Restore(l Layout) {
	if m.silenced != l.Silenced {
		m.silenced = l.Silenced
		m.barGen++
		m.owed = true
	}
	if m.silenced {
		m.silenceLiveToasts()
	}
	if l.Ratio > 0 {
		m.ratio = clampRatio(l.Ratio)
		for _, ws := range m.spaces {
			ws.ratio = m.ratio
		}
	}
	if mode, ok := ParseMode(l.Mode); ok {
		m.mode = mode
		for _, ws := range m.spaces {
			ws.mode = mode
		}
	}
	if l.Main > 0 {
		m.main = l.Main
		for _, ws := range m.spaces {
			ws.main = l.Main
		}
	}
	for _, ws := range m.spaces {
		if ws.mode == Dwindle && ws.tree == nil {
			ws.rebuildTree(m.stage(), m.grid())
		}
		m.retarget(ws)
	}
	m.recent = slices.Clone(l.Recent)
	if len(m.recent) > maxRecent {
		m.recent = m.recent[:maxRecent]
	}
}

// RestoreWorkspace opens and restores cards in ws from l using resolve, preserving any already-open cards.
func (m *Model) RestoreWorkspace(ws *Workspace, l WorkspaceLayout, resolve func(key string) Card) tea.Cmd {
	if ws == nil || !slices.Contains(m.spaces, ws) {
		return nil
	}
	if mode, ok := ParseMode(l.Mode); ok {
		ws.mode = mode
	}
	if l.Ratio > 0 {
		ws.ratio = clampRatio(l.Ratio)
	}
	if l.Main > 0 {
		ws.main = l.Main
	}
	var cmds []tea.Cmd
	// have maps card keys to existing entries.
	have := map[string]*entry{}
	for _, e := range ws.entries() {
		have[e.key()] = e
	}
	used := map[string]bool{}
	// made instantiates, restores state on, and initializes a card for key if not already open.
	made := func(key string) Card {
		if key == "" || used[key] || m.Has(key) {
			return nil
		}
		c := resolve(key)
		if c == nil || keyOf(c) != key {
			return nil
		}
		used[key] = true
		if s, ok := c.(Stateful); ok {
			if raw, kept := l.Cards[key]; kept {
				if err := s.SetState(raw); err != nil {
					cmds = append(cmds, m.unrestored(c, err))
				}
			}
		}
		cmds = append(cmds, c.Init())
		return c
	}
	place := func(key string) *entry {
		if e, ok := have[key]; ok {
			return e
		}
		var c Card
		if tabs, grouped := l.Groups[key]; !grouped {
			c = made(key)
		} else {
			visiting := map[string]bool{key: true}
			var collect func(names []string) []Card
			collect = func(names []string) []Card {
				var out []Card
				for _, tab := range names {
					if nested, ok := l.Groups[tab]; ok && !visiting[tab] {
						visiting[tab] = true
						out = append(out, collect(nested)...)
						continue
					}
					if c := made(tab); c != nil {
						leaves, _ := flattenTabs(c)
						out = append(out, leaves...)
					}
				}
				return out
			}
			held := collect(tabs)
			switch len(held) {
			case 0:
				return nil
			case 1:
				// Dissolve single-tab groups into the remaining card.
				c = held[0]
			default:
				// Keeping the saved key ensures tiles, floats, layout tree, focus, zoom, and saved state still reference this tab group.
				g := m.groupNamed(key, held[0])
				g.cards = held
				if raw, kept := l.Cards[key]; kept {
					if err := g.SetState(raw); err != nil {
						cmds = append(cmds, m.unrestored(g, err))
					}
				}
				c = g
			}
		}
		if c == nil {
			return nil
		}
		// Index by the saved key so layout references resolve here. A fallback generated group title belongs to the new run and might
		// collide with another saved key.
		e := m.newEntry(c, ws)
		have[key] = e
		return e
	}
	var tiles, floats []*entry
	for _, t := range l.Tiles {
		e := place(t.Key)
		if e == nil {
			continue
		}
		if t.Weight > 0 {
			e.weight = t.Weight
		}
		e.floating, e.fit = false, Box{}
		if !slices.Contains(tiles, e) {
			tiles = append(tiles, e)
		}
	}
	for _, f := range l.Floats {
		e := place(f.Key)
		if e == nil || slices.Contains(floats, e) {
			continue
		}
		if i := slices.Index(tiles, e); i >= 0 {
			tiles = slices.Delete(tiles, i, i+1)
		}
		e.floating = true
		e.fbox = f.Box
		cw, ch := minSize(e.card)
		e.fit = Box{W: max(cw, 0), H: max(ch, 0)}
		floats = append(floats, e)
	}
	for _, e := range ws.entries() {
		if !slices.Contains(tiles, e) && !slices.Contains(floats, e) {
			e.floating, e.fit = false, Box{}
			tiles = append([]*entry{e}, tiles...)
		}
	}
	ws.tiles, ws.floats, ws.tree, ws.zoom = tiles, floats, nil, nil
	if ws.mode == Dwindle {
		byKey := map[string]*entry{}
		for key, e := range have {
			if slices.Contains(tiles, e) {
				byKey[key] = e
			}
		}
		ws.tree = treeOf(l.Tree, byKey, map[*entry]bool{})
		for _, e := range tiles {
			if ws.tree.find(e) == nil {
				ws.insertLeaf(e, nil, m.grid())
			}
		}
		ws.syncTiles()
	}
	if e, ok := have[l.Zoom]; ok && !e.floating {
		ws.zoom = e
	}
	next := have[l.Focus]
	if next == nil {
		next = ws.focus
	}
	if next == nil && len(ws.tiles) > 0 {
		next = ws.tiles[0]
	}
	if next != ws.focus {
		if ws == m.Active() && ws.focus != nil {
			cmds = append(cmds, m.send(ws.focus, FocusMsg{}))
		}
		ws.focus = next
		if ws == m.Active() && next != nil && m.overlay == nil {
			cmds = append(cmds, m.send(next, FocusMsg{Focused: true}))
		}
	}
	if next != nil && next.floating {
		ws.raise(next)
	}
	m.retarget(ws)
	return tea.Batch(append(cmds, m.wake())...)
}
