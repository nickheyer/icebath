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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
)

// leaderState is the leader key's state: whether the keys after it wait to be pressed, the count of the leaders pressed, which tells the
// wait that ran out apart from a later one, how long the keys wait before they close on their own (zero to wait for a key), and their
// sheet as last drawn.
type leaderState struct {
	on    bool
	n     int
	wait  time.Duration
	sheet leaderSheet
	// key is the leader press that opened the sheet. A terminal gets it when no key follows.
	key tea.KeyPressMsg
	// top is the first visible row of keys on a screen too short for every row, grip is the sheet's scrollbar pointer state, and rail
	// caches the scrollbar's cells.
	top   int
	grip  render.Grip
	rail  railCells
	turns *wheel.Wheel
}

// leaderTickMsg reports that the wait for leader press number n ran out.
type leaderTickMsg struct{ n int }

// SetLeaderWait sets how long the keys after the leader wait before they close automatically. A wait of zero or less keeps them open
// until a key.
func (m *Model) SetLeaderWait(wait time.Duration) { m.leader.wait = max(wait, 0) }

// LeaderWait returns how long the keys after the leader wait before they close automatically. Zero keeps them open until a key.
func (m *Model) LeaderWait() time.Duration { return m.leader.wait }

// Whether the keys after the leader wait to be pressed now
func (m *Model) Leading() bool { return m.leader.on }

// startsLeader reports whether the key starts the leader for the current window. A window that records a key takes the key as typed. A
// window that takes every key as typed, such as a terminal, lets the leader through only while it passes the key on, and a terminal with
// locked keys does not pass it on.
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

// leaderRanOut closes the keys after the leader when their wait runs out. When a key, a click or another leader came first, the tick
// changes nothing on screen.
func (m *Model) leaderRanOut(msg leaderTickMsg) tea.Cmd {
	if !m.leader.on || msg.n != m.leader.n {
		m.unmoved = true
		return nil
	}
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	// The sheet stays while its scrollbar's thumb is held
	if m.leader.grip.Holding() {
		m.unmoved = true
		return m.beginLeader(target)
	}
	m.leader.on = false
	// A terminal gets the lone leader, which nano and Emacs use.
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

// leads reports whether a key after the leader that fires the target does something for the current window, which is the overlay while
// an overlay shows. A target command must be ready. A target action in the global context always works, and an action in another context
// works when that context is one of the window's contexts and the window answers the action. A target that is neither a command nor an
// action works in any window.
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

// leaderLook lists the leader sheet's inputs: the theme, the language version, the screen's width and the listed keys with their groups,
// which change with the focused window. The group names come from the groups and the language, so a changed group name changes the key.
type leaderLook struct {
	look, words uint64
	width       int
	items       string
}

// leaderSheet is the leader's key sheet as last drawn, kept while its inputs stay the same: its rows.
type leaderSheet struct {
	key   leaderLook
	ok    bool
	lines []strip[leaderLook]
}

// leaderItem is one key on the leader sheet: its group, which sets its rows and the name shown before them, its chord and its label.
type leaderItem struct {
	group, chord, label string
}

// leaderItems returns the leader sheet's keys in their listed order. The keys for a set of directions, such as focus left, down, up and
// right, make one item. The leader pressed twice and the cancel key come last, so their menu group is the sheet's last group.
func (m *Model) leaderItems() []leaderItem {
	var items []leaderItem
	// dir gathers the chords for one set of directions
	var dir struct {
		group, parent, label string
		chords               []string
	}
	seen := map[string]bool{}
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
			if seen[chord] {
				continue
			}
			seen[chord] = true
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

// leaderLines returns the leader sheet's rows. Each group starts on a new row right under the group before it, and its keys wrap to the
// screen's width. A group's first row starts with the group's name in the dim text color, in a name column as wide as the sheet's widest
// name, and the group's other rows leave that column blank, so the keys start render.ColumnGap columns after it on every row. The leader's
// key sits before the first row only, and the rows under it are set in by the key's width and render.ColumnGap. Every key starts
// render.ColumnGap columns after the previous key. A frame's inset keeps the text from the screen's sides and from the content above the
// sheet: insetX columns at each side and space.InsetY blank rows at the top and the bottom. The scrollbar's rail stays clear at the right
// of the text whether or not the bar shows. A screen too narrow for the name column beside every key and its label drops the name column.
// A key too wide for a row starts a new row and its label wraps under the label's first column, and a key with a chord too wide to leave
// a column for its label is left out.
func (m *Model) leaderLines(items []leaderItem) []string {
	t := m.theme
	base := lipgloss.NewStyle().Background(t.Surface)
	pad := m.insetX()
	limit := m.width - 2*pad - space.Rail
	leader := m.keys.Display(keys.LeaderID)
	head := base.Foreground(t.Ice).Bold(true).Render(leader) + base.Render(strings.Repeat(" ", render.ColumnGap))
	headW := ansi.StringWidth(leader) + render.ColumnGap
	indent := base.Render(strings.Repeat(" ", headW))
	sep := base.Render(strings.Repeat(" ", render.ColumnGap))
	var order []string
	groups := map[string][]leaderItem{}
	names := map[string]string{}
	nameW, widest := 0, 0
	for _, it := range items {
		if _, seen := groups[it.group]; !seen {
			order = append(order, it.group)
			names[it.group] = leaderGroupName(it.group)
			nameW = max(nameW, ansi.StringWidth(names[it.group]))
		}
		groups[it.group] = append(groups[it.group], it)
		widest = max(widest, ansi.StringWidth(it.chord)+1+ansi.StringWidth(it.label))
	}
	// The name column shows only while every key and its label fit on one row beside it
	nameCol := 0
	if nameW > 0 && limit-headW-nameW-render.ColumnGap >= widest {
		nameCol = nameW + render.ColumnGap
	}
	wrap := max(limit-headW-nameCol, 1)
	margin := base.Render(strings.Repeat(" ", pad))
	blank := base.Render(strings.Repeat(" ", m.width))
	var rows []string
	add := func(row string) { rows = append(rows, row) }
	for range space.InsetY {
		add(blank)
	}
	first := true
	for _, group := range order {
		line, lineW, named := "", 0, false
		flush := func() {
			if line == "" {
				return
			}
			prefix := indent
			if first {
				prefix, first = head, false
			}
			// The group's first row shows its name, and its other rows keep the name column blank
			if nameCol > 0 {
				name := ""
				if !named {
					name, named = names[group], true
				}
				if name != "" {
					prefix += base.Foreground(t.TextDim).Render(name)
				}
				prefix += base.Render(strings.Repeat(" ", nameCol-ansi.StringWidth(name)))
			}
			add(margin + prefix + line + base.Render(strings.Repeat(" ", max(0, wrap-lineW)+space.Rail+pad)))
			line, lineW = "", 0
		}
		for _, it := range groups[group] {
			chordW, labelW := ansi.StringWidth(it.chord), ansi.StringWidth(it.label)
			chord := base.Foreground(t.Accent).Bold(true).Render(it.chord) + base.Render(" ")
			if w := chordW + 1 + labelW; w <= wrap {
				if line != "" && lineW+render.ColumnGap+w > wrap {
					flush()
				}
				if line != "" {
					line, lineW = line+sep, lineW+render.ColumnGap
				}
				line, lineW = line+chord+base.Foreground(t.Text).Render(it.label), lineW+w
				continue
			}
			room := wrap - chordW - 1
			if room < 1 {
				continue
			}
			flush()
			for i, part := range wrapNote(it.label, room) {
				lead := base.Render(strings.Repeat(" ", chordW+1))
				if i == 0 {
					lead = chord
				}
				line, lineW = lead+base.Foreground(t.Text).Render(part), chordW+1+ansi.StringWidth(part)
				flush()
			}
		}
		flush()
	}
	for range space.InsetY {
		add(blank)
	}
	return rows
}

// leaderGroupName returns a group's name on the leader sheet in the window's language: the registered group word, icebath for the empty
// group's keys, and menu for the sheet's own controls. A group missing from this list shows its registered word untranslated.
func leaderGroupName(group string) string {
	switch group {
	case "":
		return lang.T("icebath")
	case "window":
		return lang.T("window")
	case "layout":
		return lang.T("layout")
	case "space":
		return lang.T("space")
	case "session":
		return lang.T("session")
	case "prompt":
		return lang.T("prompt")
	case "terminal":
		return lang.T("terminal")
	case "room":
		return lang.T("room")
	case "menu":
		return lang.T("menu")
	}
	return group
}

// leaderLeast is the narrowest screen, in columns, that shows the leader sheet.
const leaderLeast = 20

// leaderSheetNow returns the leader sheet's rows, laid out again only when the theme, the words, the screen's width or the keys it lists
// changed.
func (m *Model) leaderSheetNow() *leaderSheet {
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
	return sheet
}

// leaderFit is the leader sheet's place this frame, in screen cells: its first row, its total and visible rows of keys, and the
// scrollbar's column. ok is false while the sheet does not show.
type leaderFit struct {
	y, total, rows, barX int
	ok                   bool
}

// scrolls reports whether the sheet has more rows of keys than it shows, so they scroll beside the scrollbar.
func (f leaderFit) scrolls() bool { return f.total > f.rows }

// fitLeader returns the leader sheet's place. The sheet has its own space.InsetY blank rows at its top and bottom, and the content above
// it shows right up to its first row. On a screen too short for every row of keys, the keys scroll beside a scrollbar in the rail at the
// right of the text. A screen too short for one row of keys, or too narrow, does not show the sheet. fitLeader keeps the first visible
// row within the rows. Painting and the mouse both use it.
func (m *Model) fitLeader() leaderFit {
	if !m.leader.on || m.width < leaderLeast {
		return leaderFit{}
	}
	lines := m.leaderSheetNow().lines
	total := max(len(lines)-2*space.InsetY, 0)
	rows := min(total, m.height-barHeight-2*space.InsetY)
	if rows < 1 {
		return leaderFit{}
	}
	m.leader.top = min(max(m.leader.top, 0), total-rows)
	return leaderFit{y: m.height - rows - 2*space.InsetY, total: total, rows: rows, barX: m.width - m.insetX() - 1, ok: true}
}

// leaderBar returns the scrollbar beside the leader sheet's rows of keys, lit where the pointer is on it.
func (m *Model) leaderBar(f leaderFit) render.Scrollbar {
	return m.leader.grip.On(render.Scrollbar{Height: f.rows, Total: f.total, Offset: m.leader.top, Visible: f.rows})
}

// paintLeader paints the leader sheet across the screen's bottom rows while the keys after the leader wait, over everything under it. On
// a screen too short for every row of keys, the visible rows scroll beside a scrollbar.
func (m *Model) paintLeader() {
	f := m.fitLeader()
	if !f.ok {
		return
	}
	lines := m.leader.sheet.lines
	y := f.y
	for i := range space.InsetY {
		lines[i].draw(m.buf, 0, y)
		y++
	}
	for i := range f.rows {
		lines[space.InsetY+m.leader.top+i].draw(m.buf, 0, y+i)
	}
	if f.scrolls() {
		for i, cell := range m.leader.rail.of(m, m.leaderBar(f)) {
			cell.draw(m.buf, f.barX, y+i)
		}
	}
	y += f.rows
	for i := range space.InsetY {
		lines[len(lines)-space.InsetY+i].draw(m.buf, 0, y)
		y++
	}
}

// leaderMouse takes the mouse while the leader sheet shows, and reports false for what passes on: a press off the sheet's scrollbar,
// which closes the sheet, and the pointer and the wheel off the sheet. The wheel over the sheet scrolls its rows of keys, the scrollbar's
// caps page them, its thumb follows a drag anywhere until the button comes up, and the bar lights under the pointer. Each of them starts
// the sheet's wait again, so the keys do not close while the user reads them.
func (m *Model) leaderMouse(msg tea.MouseMsg) (tea.Cmd, bool) {
	f := m.fitLeader()
	if !f.ok {
		return nil, false
	}
	lead := &m.leader
	mo := msg.Mouse()
	bar := m.leaderBar(f)
	row := mo.Y - f.y - space.InsetY
	onSheet := mo.Y >= f.y
	onBar := f.scrolls() && mo.X >= f.barX+1-space.Rail && row >= 0 && row < f.rows
	stay := func() tea.Cmd {
		m.owed = true
		target := m.overlay
		if target == nil {
			target = m.focused()
		}
		return m.beginLeader(target)
	}
	switch msg := msg.(type) {
	case tea.MouseMotionMsg:
		if top, held := lead.grip.Drag(bar, row, msg.Button == tea.MouseLeft); held {
			lead.top = top
			return stay(), true
		}
		lit := lead.grip.Hover(bar, row, onBar)
		if lit {
			m.owed = true
		}
		if !onSheet {
			return nil, false
		}
		m.unmoved = !lit
		return nil, true
	case tea.MouseReleaseMsg:
		if lead.grip.Release() {
			lead.grip.Hover(m.leaderBar(f), row, onBar)
			return stay(), true
		}
		return nil, onSheet
	case tea.MouseWheelMsg:
		if !onSheet {
			return nil, false
		}
		if !f.scrolls() {
			m.unmoved = true
			return nil, true
		}
		step := wheelStep(&lead.turns, msg, m.now())
		if step == 0 {
			m.unmoved = true
			return nil, true
		}
		lead.top += step
		return stay(), true
	case tea.MouseClickMsg:
		if !onBar || msg.Button != tea.MouseLeft {
			return nil, false
		}
		switch hit, top := lead.grip.Press(bar, row); hit {
		case render.ScrollPageUp:
			lead.top -= max(f.rows-1, 1)
		case render.ScrollPageDown:
			lead.top += max(f.rows-1, 1)
		case render.ScrollJump:
			lead.top = top
		}
		return stay(), true
	}
	return nil, false
}
