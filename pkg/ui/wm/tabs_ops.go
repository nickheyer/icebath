package wm

import (
	"slices"
	"strconv"

	tea "charm.land/bubbletea/v2"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// drop removes card c from the tab group and clamps the active index.
func (g *Tabs) drop(c Card) bool {
	i := slices.Index(g.cards, c)
	if i < 0 {
		return false
	}
	g.cards = slices.Delete(g.cards, i, i+1)
	if i < g.active || g.active >= len(g.cards) {
		g.active = max(g.active-1, 0)
	}
	return true
}

// held returns the tab matching key, or nil.
func (g *Tabs) held(key string) Card {
	for _, c := range g.cards {
		if keyOf(c) == key {
			return c
		}
	}
	return nil
}

// newGroup creates a numbered Tabs container wrapping c.
func (m *Model) newGroup(c Card) *Tabs {
	m.groups++
	return NewTabs(m.theme, lang.T("TABS %d", m.groups), m.theme.Glyphs.Card, c)
}

// groupNamed creates a Tabs container wrapping c with the saved layout title as its key, advancing m.groups past any numeric suffix
// so later groups do not collide. Empty or duplicate titles fall back to a new generated group number.
func (m *Model) groupNamed(title string, c Card) *Tabs {
	if title == "" || m.Has(title) {
		return m.newGroup(c)
	}
	// Extract trailing digits when the title matches the localized numbered group format.
	digits := len(title)
	for digits > 0 && title[digits-1] >= '0' && title[digits-1] <= '9' {
		digits--
	}
	if n, err := strconv.Atoi(title[digits:]); err == nil && n > m.groups && lang.T("TABS %d", n) == title {
		m.groups = n
	}
	return NewTabs(m.theme, title, m.theme.Glyphs.Card, c)
}

// besideTile returns the adjacent tiled entry next to e (preferring next over previous).
func besideTile(ws *Workspace, e *entry) *entry {
	i := slices.Index(ws.tiles, e)
	switch {
	case i < 0:
		return nil
	case i+1 < len(ws.tiles):
		return ws.tiles[i+1]
	case i > 0:
		return ws.tiles[i-1]
	}
	return nil
}

// flattenTabs extracts all leaf cards in order along with the active leaf index (0 for a single card).
func flattenTabs(c Card) ([]Card, int) {
	if c == nil {
		return nil, 0
	}
	sub, grouped := c.(*Tabs)
	if !grouped {
		return []Card{c}, 0
	}
	var out []Card
	active := 0
	for i, child := range sub.cards {
		leaves, childActive := flattenTabs(child)
		if i == sub.active {
			active = len(out) + childActive
		}
		out = append(out, leaves...)
	}
	if len(out) == 0 {
		return nil, 0
	}
	return out, min(active, len(out)-1)
}

// JoinTab merges the focused tiled card (or flattened tab group) into an adjacent tile as tabs.
func (m *Model) JoinTab() tea.Cmd {
	ws, e := m.Active(), m.focused()
	if ws == nil || e == nil || e.floating {
		return m.nudge()
	}
	target := besideTile(ws, e)
	if target == nil {
		return m.nudge()
	}
	moving := e.card
	added, activeOff := flattenTabs(moving)
	if len(added) == 0 {
		return m.nudge()
	}
	var cmds []tea.Cmd
	if sub, grouped := moving.(*Tabs); grouped {
		if shown, _ := sub.Active(); shown != nil {
			_, cmd := shown.Update(FocusMsg{})
			cmds = append(cmds, cmd)
		}
	} else {
		_, cmd := moving.Update(FocusMsg{})
		cmds = append(cmds, cmd)
	}
	wasShowing := showing(target)
	for _, s := range e.sheets {
		s.host = target
		target.sheets = append(target.sheets, s)
	}
	e.sheets = nil
	ws.remove(e)
	g, grouped := target.card.(*Tabs)
	if !grouped {
		g = m.newGroup(target.card)
		g.focused = ws == m.Active() && ws.focus == target && m.overlay == nil
		target.card = g
	} else if shown, _ := g.Active(); shown != nil {
		_, cmd := shown.Update(FocusMsg{})
		cmds = append(cmds, cmd)
	}
	base := len(g.cards)
	g.cards = append(g.cards, added...)
	g.active = base + activeOff
	if now := showing(target); now != nil && now != wasShowing {
		cmds = append(cmds, m.showSheet(target))
	}
	target.dirty = true
	m.barGen++
	m.retarget(ws)
	return tea.Batch(append(cmds, m.focusEntry(target))...)
}

// SplitTab extracts the active tab into its own tile, dissolving single-tab groups.
func (m *Model) SplitTab() tea.Cmd {
	ws, e := m.Active(), m.focused()
	if ws == nil || e == nil {
		return m.nudge()
	}
	g, grouped := e.card.(*Tabs)
	if !grouped || len(g.cards) < 2 {
		return m.nudge()
	}
	c, _ := g.Active()
	_, cmd := c.Update(FocusMsg{})
	cmds := []tea.Cmd{cmd}
	g.drop(c)
	if len(g.cards) == 1 {
		e.card = g.cards[0]
	}
	e.dirty = true
	ne := m.adopt(ws, c, e.frame())
	if len(e.sheets) > 0 {
		kept := e.sheets[:0]
		for _, s := range e.sheets {
			if s.of == c {
				s.host = ne
				ne.sheets = append(ne.sheets, s)
			} else {
				kept = append(kept, s)
			}
		}
		clear(e.sheets[len(kept):])
		e.sheets = kept
		if len(e.sheets) == 0 && e.urgency == Pulse {
			e.urgency = Calm
		}
		if showing(e) != nil {
			cmds = append(cmds, m.showSheet(e))
		}
		if showing(ne) != nil {
			cmds = append(cmds, m.showSheet(ne))
		}
		m.barGen++
	}
	m.retarget(ws)
	return tea.Batch(append(cmds, m.focusEntry(ne), m.trimFloats(ws), m.wake())...)
}

// CycleTab cycles the active tab by d in the focused tab group.
func (m *Model) CycleTab(d int) tea.Cmd {
	e := m.focused()
	if e == nil {
		return m.nudge()
	}
	g, grouped := e.card.(*Tabs)
	if !grouped || len(g.cards) < 2 {
		return m.nudge()
	}
	wasShowing := showing(e)
	e.dirty = true
	m.reshape()
	cmd := g.cycle(d)
	var arm tea.Cmd
	if now := showing(e); now != nil && now != wasShowing {
		arm = m.showSheet(e)
	}
	return tea.Batch(cmd, arm, m.wake())
}

// OpenTab opens c as a new tab in the focused tile, or as a new window if unfocused/floating.
func (m *Model) OpenTab(c Card) tea.Cmd {
	if c == nil {
		return nil
	}
	if key := keyOf(c); key != "" {
		if existing, _ := m.Find(key); existing != nil {
			return m.Focus(existing)
		}
	}
	ws, e := m.Active(), m.focused()
	if ws == nil {
		return nil
	}
	if e == nil || e.floating {
		return m.Open(ws, c)
	}
	added, activeOff := flattenTabs(c)
	if len(added) == 0 {
		return nil
	}
	g, grouped := e.card.(*Tabs)
	if !grouped {
		g = m.newGroup(e.card)
		g.focused = ws.focus == e && m.overlay == nil
		e.card = g
	}
	var cmds []tea.Cmd
	if shown, _ := g.Active(); shown != nil {
		_, cmd := shown.Update(FocusMsg{})
		cmds = append(cmds, cmd)
	}
	base := len(g.cards)
	g.cards = append(g.cards, added...)
	g.active = base + activeOff
	e.dirty = true
	m.retarget(ws)
	for _, tab := range added {
		cmds = append(cmds, tab.Init())
	}
	if ws.focus == e && m.overlay == nil {
		cmds = append(cmds, m.send(e, FocusMsg{Focused: true}))
	}
	return tea.Batch(append(cmds, m.wake())...)
}

// closeTab closes tab c in g, dissolving single-tab groups or closing empty frames.
func (m *Model) closeTab(e *entry, g *Tabs, c Card) tea.Cmd {
	dropCmd := m.dropSheetsOf(e, c)
	_, focusCmd := c.Update(FocusMsg{})
	_, closeCmd := c.Update(ClosedMsg{})
	cmds := []tea.Cmd{dropCmd, focusCmd, closeCmd}
	g.drop(c)
	switch len(g.cards) {
	case 0:
		return tea.Batch(append(cmds, m.closeEntry(e))...)
	case 1:
		e.card = g.cards[0]
	}
	e.dirty = true
	m.reshape()
	if e.ws != nil && e.ws.focus == e && e.ws == m.Active() && m.overlay == nil {
		cmds = append(cmds, m.send(e, FocusMsg{Focused: true}))
	}
	return tea.Batch(append(cmds, m.wake())...)
}

// groupOf returns the enclosing frame entry and Tabs group for c if c is a tab inside it.
func (m *Model) groupOf(c Card) (*entry, *Tabs) {
	e := m.entryOf(c)
	if e == nil || e.card == c {
		return nil, nil
	}
	g, grouped := e.card.(*Tabs)
	if !grouped {
		return nil, nil
	}
	return e, g
}
