package wm

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
)

// The leader key as it stands: whether the keys after it wait to be pressed, the count of the leaders pressed, which names the one a wait
// that ran out was for, how long the keys wait before they close by themselves, zero for until a key, and their sheet as last drawn
type leaderState struct {
	on    bool
	n     int
	wait  time.Duration
	sheet leaderSheet
	// key is the leader press that opened the sheet. A terminal gets it when no key follows.
	key tea.KeyPressMsg
}

// The wait of the leader of the count ran out
type leaderTickMsg struct{ n int }

// Has the keys after the leader close by themselves once they waited this long, a wait of zero or less keeping them until a key
func (m *Model) SetLeaderWait(wait time.Duration) { m.leader.wait = max(wait, 0) }

// How long the keys after the leader wait before they close by themselves, zero for until a key
func (m *Model) LeaderWait() time.Duration { return m.leader.wait }

// Whether the keys after the leader wait to be pressed now
func (m *Model) Leading() bool { return m.leader.on }

// Whether the key starts the leader for the window in hand: a window recording a key takes it as typed, and one that takes every key as
// typed, such as a terminal, lets the leader through only while it passes the key on, which a terminal whose keys are locked does not
func (m *Model) startsLeader(target *entry, msg tea.KeyPressMsg) bool {
	if !m.keys.Leads(msg) {
		return false
	}
	if target == nil {
		return true
	}
	if slices.Contains(contextsOf(target.card), keys.Capture) {
		return false
	}
	return !raw(target.card) || passes(target.card, msg)
}

// rawLeaderWait is a terminal's leader wait when no wait is set.
// Vim waits as long for the rest of a mapping.
const rawLeaderWait = time.Second

// Shows the keys after the leader, which then wait for a key. For no longer than the wait when one is set
func (m *Model) beginLeader(target *entry) tea.Cmd {
	m.leader.on = true
	m.leader.n++
	wait := m.leader.wait
	// A terminal always has a wait, so its program gets a lone leader.
	if wait <= 0 && target != nil && raw(target.card) {
		wait = rawLeaderWait
	}
	if wait <= 0 {
		return m.wake()
	}
	n := m.leader.n
	return tea.Batch(m.wake(), tea.Tick(wait, func(time.Time) tea.Msg { return leaderTickMsg{n: n} }))
}

// Closes the keys after the leader once their wait ran out, unless a key, a click or another leader came first, which leaves what shows as
// it is
func (m *Model) leaderRanOut(msg leaderTickMsg) tea.Cmd {
	if !m.leader.on || msg.n != m.leader.n {
		m.unmoved = true
		return nil
	}
	m.leader.on = false
	// A terminal gets the lone leader, which nano and Emacs use.
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	if target != nil && raw(target.card) {
		return tea.Batch(m.send(target, m.leader.key), m.wake())
	}
	return m.wake()
}

// leaderKey handles the key after the leader.
// The leader again reaches the window, and a cancel key closes the sheet.
// A bound key fires its first action that works in the focused window.
// A terminal gets any other key after the leader, and any other window rattles.
func (m *Model) leaderKey(target *entry, msg tea.KeyPressMsg) tea.Cmd {
	m.leader.on = false
	second := m.keys.After(msg)
	switch {
	case second.Again:
		if target == nil {
			return m.wake()
		}
		return tea.Batch(m.send(target, msg), m.wake())
	case second.Cancel:
		return m.wake()
	}
	for _, id := range second.Targets {
		if m.leads(id) {
			return tea.Batch(m.Fire(id), m.wake())
		}
	}
	// A terminal gets an unbound pair as typed, so Emacs still saves with C-x C-s.
	if target != nil && raw(target.card) {
		return tea.Batch(m.send(target, m.leader.key), m.send(target, msg), m.wake())
	}
	return tea.Batch(m.nudge(), m.wake())
}

// Whether a key after the leader that fires the target does something for the window in hand, the overlay when one is up: its command is
// ready, or its action is one of the window's contexts the window has a use for, or of every window. A target that names neither is for
// any window
func (m *Model) leads(target string) bool {
	if c, ok := m.command(target); ok {
		return c.Ready()
	}
	a, ok := m.keys.Action(target)
	if !ok || a.Context == keys.Global {
		return true
	}
	e := m.overlay
	if e == nil {
		e = m.focused()
	}
	if e == nil {
		return false
	}
	return slices.Contains(contextsOf(e.card), a.Context) && answers(e.card, target)
}

// What the sheet of the keys after the leader is drawn from: the theme, the words of the app, the width of the screen and the keys it
// lists, which change with the window in hand
type leaderLook struct {
	look, words uint64
	width       int
	items       string
}

// Lines of the sheet of the keys after the leader as last drawn, kept while what they were drawn from stays the same
type leaderSheet struct {
	key   leaderLook
	ok    bool
	lines []strip[leaderLook]
}

// One key of the sheet: the line of its group, its keys and what it does
type leaderItem struct {
	group, chord, label string
}

// Keys of the sheet in the order they are listed, those of a set of directions, such as focus left, down, up and right, as one item, then
// the leader pressed twice and the key that cancels
func (m *Model) leaderItems() []leaderItem {
	var items []leaderItem
	// Keys of the set of directions being gathered
	var dir struct {
		group, parent, label string
		chords               []string
	}
	flush := func() {
		if len(dir.chords) > 0 {
			items = append(items, leaderItem{group: dir.group, chord: strings.Join(dir.chords, " "), label: dir.label})
		}
		dir.parent, dir.chords = "", nil
	}
	for _, a := range m.keys.InContexts([]string{keys.Leader}) {
		target, ok := keys.LeadsTo(a.ID)
		chord := m.keys.Display(a.ID)
		if !ok || a.Context != keys.Leader || a.Quiet || chord == "" || !m.leads(target) {
			continue
		}
		cut := strings.LastIndexByte(a.ID, '.')
		parent, way := a.ID[:cut], a.ID[cut+1:]
		if !slices.Contains([]string{"left", "down", "up", "right"}, way) {
			flush()
			items = append(items, leaderItem{group: a.Group, chord: chord, label: a.LabelText()})
			continue
		}
		if parent != dir.parent {
			flush()
			dir.group, dir.parent = a.Group, parent
			dir.label = lang.Copy("key", parent, "label", strings.TrimSuffix(a.Label, " "+way))
		}
		dir.chords = append(dir.chords, chord)
	}
	flush()
	for _, a := range m.keys.InContexts([]string{keys.Leader}) {
		chord := ""
		switch {
		case a.Context != keys.Leader:
		case keys.Literal(a.ID):
			chord = m.keys.Display(keys.LeaderID)
		case keys.Cancels(a.ID):
			chord = m.keys.Display(a.ID)
		}
		if chord != "" {
			items = append(items, leaderItem{group: a.Group, chord: chord, label: a.LabelText()})
		}
	}
	return items
}

// leaderLines returns the sheet's rows: each group's keys on separate rows wrapped to the screen width, with the leader's key before the
// first row and the other rows indented under it. A blank row starts and ends the sheet, and the text keeps a frame's inset from the
// screen's sides, so nothing beside or above the sheet touches its text.
func (m *Model) leaderLines(items []leaderItem) []string {
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	var order []string
	groups := map[string][]string{}
	for _, it := range items {
		if _, seen := groups[it.group]; !seen {
			order = append(order, it.group)
		}
		groups[it.group] = append(groups[it.group],
			base.Foreground(t.Accent).Bold(true).Render(it.chord)+base.Render(" ")+base.Foreground(t.Text).Render(it.label))
	}
	head := base.Foreground(t.Ice).Bold(true).Render(m.keys.Display(keys.LeaderID)) + base.Render("  ")
	indent := base.Render(strings.Repeat(" ", ansi.StringWidth(head)))
	sep := base.Render("   ")
	pad := m.insetX()
	limit := m.width - 2*pad
	wrap := limit - ansi.StringWidth(head)
	var lines []string
	for _, g := range order {
		line := ""
		for _, it := range groups[g] {
			if line != "" && ansi.StringWidth(line)+ansi.StringWidth(sep)+ansi.StringWidth(it) > wrap {
				lines = append(lines, line)
				line = ""
			}
			if line != "" {
				line += sep
			}
			line += it
		}
		lines = append(lines, line)
	}
	blank := base.Render(strings.Repeat(" ", m.width))
	rows := make([]string, 0, len(lines)+2)
	rows = append(rows, blank)
	for i := range lines {
		prefix := indent
		if i == 0 {
			prefix = head
		}
		line := prefix + lines[i]
		rows = append(rows, base.Render(strings.Repeat(" ", pad))+line+base.Render(strings.Repeat(" ", max(0, limit-ansi.StringWidth(line))+pad)))
	}
	return append(rows, blank)
}

// paintLeader paints the leader sheet across the screen's bottom rows while the keys after the leader wait, over everything under it.
// When the screen is too short, it leaves out the first rows of keys and keeps the leading blank row.
func (m *Model) paintLeader() {
	if !m.leader.on || m.width < 20 || m.height <= barHeight+1 {
		return
	}
	items := m.leaderItems()
	var said strings.Builder
	for _, it := range items {
		said.WriteString(it.group + "\x00" + it.chord + "\x00" + it.label + "\x01")
	}
	key := leaderLook{look: m.look, words: lang.Version(), width: m.width, items: said.String()}
	sheet := &m.leader.sheet
	if !sheet.ok || sheet.key != key {
		texts := m.leaderLines(items)
		sheet.ok, sheet.key = true, key
		sheet.lines = slices.Grow(sheet.lines[:0], len(texts))[:len(texts)]
		for i, text := range texts {
			sheet.lines[i].set(m, key, text, ansi.StringWidth(text))
		}
	}
	lines := sheet.lines
	skip := max(len(lines)-(m.height-barHeight), 0)
	y := m.height - len(lines) + skip
	for i := range lines {
		if i > 0 && i <= skip {
			continue
		}
		lines[i].draw(m.buf, 0, y)
		y++
	}
}
