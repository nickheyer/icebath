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

// leaderState tracks leader-key mode, timeout, scroll offset, and cached sheet rows.
type leaderState struct {
	on    bool
	n     int
	wait  time.Duration
	sheet leaderSheet
	// key stores the initial leader press, forwarded to Raw cards on timeout or unbound second key.
	key tea.KeyPressMsg
	// top is the scroll row offset; grip and rail manage the sheet scrollbar.
	top   int
	grip  render.Grip
	rail  railCells
	turns *wheel.Wheel
}

// leaderTickMsg fires when leader timeout n expires.
type leaderTickMsg struct{ n int }

// SetLeaderWait sets the auto-close timeout for leader mode (<= 0 disables timeout).
func (m *Model) SetLeaderWait(wait time.Duration) { m.leader.wait = max(wait, 0) }

// LeaderWait returns the leader auto-close timeout (0 means no timeout).
func (m *Model) LeaderWait() time.Duration { return m.leader.wait }

// Leading reports whether leader mode is currently active.
func (m *Model) Leading() bool { return m.leader.on }

// startsLeader reports whether msg enters leader mode for target, respecting Capture and Raw cards.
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

// rawLeaderWait is the default leader timeout for Raw cards when SetLeaderWait is 0.
const rawLeaderWait = time.Second

// beginLeader activates leader mode and starts the timeout timer if configured.
func (m *Model) beginLeader(target *entry) tea.Cmd {
	m.leader.on = true
	m.leader.n++
	wait := m.leader.wait
	// Raw cards always time out so a lone leader press still reaches the underlying program.
	if wait <= 0 && target != nil && raw(target.card) {
		wait = rawLeaderWait
	}
	if wait <= 0 {
		return m.wake()
	}
	n := m.leader.n
	return tea.Batch(m.wake(), tea.Tick(wait, func(time.Time) tea.Msg { return leaderTickMsg{n: n} }))
}

// leaderRanOut closes leader mode on timeout unless superseded, forwarding the initial leader key to Raw cards.
func (m *Model) leaderRanOut(msg leaderTickMsg) tea.Cmd {
	if !m.leader.on || msg.n != m.leader.n {
		m.unmoved = true
		return nil
	}
	target := m.overlay
	if target == nil {
		target = m.focused()
	}
	// Keep the sheet open while dragging its scrollbar thumb.
	if m.leader.grip.Holding() {
		m.unmoved = true
		return m.beginLeader(target)
	}
	m.leader.on = false
	// Forward the lone leader key to Raw cards (for example, nano or Emacs).
	if target != nil && raw(target.card) {
		return tea.Batch(m.send(target, m.leader.key), m.wake())
	}
	return m.wake()
}

// leaderKey dispatches the follow-up key after a leader press, forwarding unbound pairs to Raw cards.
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
	// Forward unbound sequences to Raw cards (for example, C-x C-s in Emacs).
	if target != nil && raw(target.card) {
		return tea.Batch(m.send(target, m.leader.key), m.send(target, msg), m.wake())
	}
	return tea.Batch(m.nudge(), m.wake())
}

// leads reports whether target command or action is valid in the active overlay or focused window.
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

// leaderLook is the cache key for rendered leader sheet rows.
type leaderLook struct {
	look, words uint64
	width       int
	items       string
}

// leaderSheet caches rendered leader sheet rows.
type leaderSheet struct {
	key   leaderLook
	ok    bool
	lines []strip[leaderLook]
}

// leaderItem represents one keybinding entry on the leader sheet.
type leaderItem struct {
	group, chord, label string
}

// leaderItems collects active leader bindings, collapsing directional groups and appending literal/cancel keys last.
func (m *Model) leaderItems() []leaderItem {
	var items []leaderItem
	// dir accumulates chords for a directional keybinding group.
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

// leaderLines formats leader items into wrapped rows grouped by category, reserving space.Rail columns on the right.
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
	// Show the group name column only when every item fits on a single row beside it.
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
			// Render the group name on its first row and indent subsequent rows.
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

// leaderGroupName returns the localized display name for a leader key group.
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

// leaderLeast is the minimum screen width required to display the leader sheet.
const leaderLeast = 20

// leaderSheetNow returns the cached leader sheet rows, rebuilding when theme, locale, width, or bindings change.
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

// leaderFit describes the leader sheet's screen geometry and visibility.
type leaderFit struct {
	y, total, rows, barX int
	ok                   bool
}

// scrolls reports whether the leader sheet has more rows than currently visible.
func (f leaderFit) scrolls() bool { return f.total > f.rows }

// fitLeader computes the leader sheet placement at the bottom of the screen and clamps scroll offset.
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

// leaderBar builds the Scrollbar state for the leader sheet.
func (m *Model) leaderBar(f leaderFit) render.Scrollbar {
	return m.leader.grip.On(render.Scrollbar{Height: f.rows, Total: f.total, Offset: m.leader.top, Visible: f.rows})
}

// paintLeader renders the leader sheet and optional scrollbar at the bottom of the screen.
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

// leaderMouse handles scrollbar and wheel input on the leader sheet, refreshing the timeout on interaction.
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
