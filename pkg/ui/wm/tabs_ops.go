package wm

import (
	"slices"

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

// JoinTab merges the focused tiled card into an adjacent tile as a tab.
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
	_, cmd := moving.Update(FocusMsg{})
	cmds := []tea.Cmd{cmd}
	ws.remove(e)
	g, grouped := target.card.(*Tabs)
	if !grouped {
		g = m.newGroup(target.card)
		target.card = g
	} else if shown, _ := g.Active(); shown != nil {
		_, cmd := shown.Update(FocusMsg{})
		cmds = append(cmds, cmd)
	}
	g.cards = append(g.cards, moving)
	g.active = len(g.cards) - 1
	target.dirty = true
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
	e.dirty = true
	m.reshape()
	return tea.Batch(g.cycle(d), m.wake())
}

// OpenTab opens c as a new tab in the focused tile, or as a new window if unfocused/floating.
func (m *Model) OpenTab(c Card) tea.Cmd {
	ws, e := m.Active(), m.focused()
	if ws == nil || c == nil {
		return nil
	}
	if e == nil || e.floating {
		return m.Open(ws, c)
	}
	g, grouped := e.card.(*Tabs)
	if !grouped {
		g = m.newGroup(e.card)
		e.card = g
	}
	shown, _ := g.Active()
	_, cmd := shown.Update(FocusMsg{})
	g.cards = append(g.cards, c)
	g.active = len(g.cards) - 1
	e.dirty = true
	m.retarget(ws)
	return tea.Batch(cmd, c.Init(), m.send(e, FocusMsg{Focused: ws.focus == e}), m.wake())
}

// closeTab closes tab c in g, dissolving single-tab groups or closing empty frames.
func (m *Model) closeTab(e *entry, g *Tabs, c Card) tea.Cmd {
	_, focusCmd := c.Update(FocusMsg{})
	_, closeCmd := c.Update(ClosedMsg{})
	cmds := []tea.Cmd{focusCmd, closeCmd}
	g.drop(c)
	switch len(g.cards) {
	case 0:
		return tea.Batch(append(cmds, m.closeEntry(e))...)
	case 1:
		e.card = g.cards[0]
	}
	e.dirty = true
	m.reshape()
	if e.ws != nil && e.ws.focus == e && e.ws == m.Active() {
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
