package cards

import (
	"math"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts for menu area navigation and focused page content.
const (
	MenuAreasContext = "menu.areas"
	MenuPageContext  = "menu.page"
)

// menuWide is the minimum width at which the areas list displays beside the active page.
const menuWide = 96

// menuWidth and menuHeight are default dimensions for a menu dialog on large screens.
const menuWidth, menuHeight = 128, 36

// MenuSpec configures a two-pane menu dialog with selectable areas and per-area pages.
type MenuSpec struct {
	Key string
	// Areas is the pick list shown in the left rail (or full-width when narrow or searched).
	Areas *List
	// Area returns the area ID for the currently selected row in Areas, or empty if none.
	Area func() string
	// Page lazily builds the Hub for area id, or returns nil if the area has no page.
	Page func(id string) (*Hub, tea.Cmd)
	// Rail returns the maximum width of area names or headings to size the left rail.
	Rail func() int
}

// Menu displays a list of areas alongside each area's page Hub, collapsing to one pane on narrow screens or active searches.
type Menu struct {
	env    *Env
	spec   MenuSpec
	screen func() (int, int)
	// areas hosts the area pick list and any views pushed from search results.
	areas *Hub
	// pages caches lazily built area Hubs by area ID (nil if an area has no page).
	pages map[string]*Hub
	// view is the currently displayed area ID; want is an area ID pending selection once rows load.
	view, want string
	// inside reports whether focus is currently on the active page pane.
	inside bool
	// direct reports whether the user opened a single direct task without navigating elsewhere.
	direct bool
	shown  bool
	w, h   int
	// rail is the areas pane width at last paint; split is the page pane starting column (0 when single-pane).
	rail, split int
	// held tracks the pane with an active pointer grab; pointed tracks the pane under the cursor.
	held, pointed *Hub
	// sides caches the composited side-by-side layout.
	sides railShot
	// trailNames and trailForms cache generated breadcrumb title variants.
	trailNames []string
	trailForms []string
}

// railShot caches composited two-pane views and per-row combinations.
type railShot struct {
	ok                bool
	w, h, rail, split int
	look              look
	left, right       string
	view              string
	rows              map[[2]string]string
}

// Window manager interfaces forwarded to the focused Menu pane.
var _ interface {
	wm.Card
	wm.Titled
	wm.Keyed
	wm.Glypher
	wm.Statuser
	wm.Cursorer
	wm.Hinter
	wm.Contexter
	wm.Raw
	wm.Typer
	wm.Selectable
	wm.Sized
	wm.Backer
	wm.Grabber
	wm.Hoverer
	wm.Wheeler
	wm.Answerer
	wm.Holder
	wm.Animator
	wm.Waker
} = (*Menu)(nil)

// NewMenu creates a Menu dialog sized from screen, initially focusing the areas list.
func NewMenu(env *Env, spec MenuSpec, screen func() (int, int)) *Menu {
	m := &Menu{env: env, spec: spec, screen: screen, pages: map[string]*Hub{}}
	m.areas = NewHub(env, spec.Key, spec.Areas, screen)
	m.areas.menu = m
	return m
}

// Home returns the areas Hub.
func (m *Menu) Home() *Hub { return m.areas }

// Rail reports whether the areas list should render as a left rail.
func (m *Menu) Rail() bool {
	return m.wide() && m.areas.Depth() == 0 && m.spec.Areas.Query() == ""
}

// wide reports whether the menu width supports side-by-side panes.
func (m *Menu) wide() bool {
	w := m.w
	if w == 0 {
		w, _ = m.MinSize()
	}
	return w >= menuWide
}

// Go selects area id, builds its page if needed, and focuses the page when inside is true.
func (m *Menu) Go(id string, inside bool) tea.Cmd {
	cmd := m.areas.PopTo(m.spec.Areas)
	if l := m.spec.Areas; l.Query() != "" {
		before := l.Query()
		l.unfilter()
		cmd = tea.Batch(cmd, l.searchedSince(before))
	}
	m.want = ""
	if !m.point(id) {
		m.want = id
	}
	m.direct = false
	built := m.show(id)
	m.inside = inside && m.page() != nil
	return tea.Batch(cmd, built)
}

// Search filters the areas list by query and focuses the areas pane.
func (m *Menu) Search(words string) tea.Cmd {
	cmd := m.areas.PopTo(m.spec.Areas)
	m.out()
	l := m.spec.Areas
	before := l.Query()
	l.bar.Close()
	l.Filter(words)
	return tea.Batch(cmd, l.searchedSince(before))
}

// Drop discards the cached page for area id so it is built on next visit.
func (m *Menu) Drop(id string) tea.Cmd {
	page, built := m.pages[id]
	if !built {
		return nil
	}
	delete(m.pages, id)
	if m.view == id {
		m.view, m.inside = "", false
	}
	if page == nil {
		return nil
	}
	// Notify the removed page that it is leaving the screen permanently.
	return m.send(page, wm.FocusMsg{})
}

// DropOthers discards all cached area pages except the active one.
func (m *Menu) DropOthers() tea.Cmd {
	var cmds []tea.Cmd
	for id := range m.pages {
		if id != m.view {
			cmds = append(cmds, m.Drop(id))
		}
	}
	return tea.Batch(cmds...)
}

// Page returns the cached Hub for area id, or nil if unbuilt.
func (m *Menu) Page(id string) *Hub { return m.pages[id] }

// Direct marks that the user navigated directly to a single task; cleared on other menu actions.
func (m *Menu) Direct() { m.direct = true }

// page returns the active page Hub, or nil.
func (m *Menu) page() *Hub { return m.pages[m.view] }

// keyed returns the currently focused Hub (active page or areas).
func (m *Menu) keyed() *Hub {
	if page := m.page(); m.inside && page != nil {
		return page
	}
	return m.areas
}

// shows reports whether hub h is currently visible in the menu.
func (m *Menu) shows(h *Hub) bool {
	return m.shown && (h == m.areas || h == m.page())
}

// home returns focus from a page to areas, or dismisses the menu from areas.
func (m *Menu) home(h *Hub) tea.Cmd {
	if h == m.areas {
		return wm.RequestDismissOf(m)
	}
	m.out()
	return nil
}

// in moves focus to the active page if one exists.
func (m *Menu) in() {
	if m.page() != nil {
		m.inside, m.direct = true, false
	}
}

// out moves focus back to the areas pane.
func (m *Menu) out() { m.inside, m.direct = false, false }

// show displays area id's page, lazily building it and sending FocusMsg when becoming visible.
func (m *Menu) show(id string) tea.Cmd {
	was := m.view
	m.view = id
	if page, built := m.pages[id]; built || m.spec.Page == nil {
		if page != nil && m.shown && was != id {
			return m.send(page, wm.FocusMsg{Focused: true})
		}
		return nil
	}
	page, cmd := m.spec.Page(id)
	m.pages[id] = page
	if page == nil {
		return cmd
	}
	page.menu = m
	cmds := []tea.Cmd{cmd, page.Init()}
	if m.shown {
		cmds = append(cmds, m.send(page, wm.FocusMsg{Focused: true}))
	}
	return tea.Batch(cmds...)
}

// point moves the areas cursor to the row matching area id, returning false if not found.
func (m *Menu) point(id string) bool {
	if m.spec.Area() == id {
		return true
	}
	l := m.spec.Areas
	at := l.sel
	for i := range l.data.rows {
		if l.selectRow(i) && m.spec.Area() == id {
			return true
		}
	}
	l.sel = at
	l.rev++
	return false
}

// follow syncs the visible page with the selected area row or fulfills a pending want selection.
func (m *Menu) follow() tea.Cmd {
	if m.want != "" {
		if m.point(m.want) || len(m.spec.Areas.data.rows) > 0 {
			m.want = ""
		}
		return nil
	}
	if m.inside || m.areas.Depth() > 0 {
		return nil
	}
	id := m.spec.Area()
	if id == "" || id == m.view {
		return nil
	}
	m.direct = false
	return m.show(id)
}

// send dispatches msg to hub h.
func (m *Menu) send(h *Hub, msg tea.Msg) tea.Cmd {
	_, cmd := h.Update(msg)
	return cmd
}

// toKeyed dispatches msg to the focused pane and updates area follow state.
func (m *Menu) toKeyed(msg tea.Msg) tea.Cmd {
	cmd := m.send(m.keyed(), msg)
	return tea.Batch(cmd, m.follow())
}

// holder returns the Menu hub containing card c, or nil.
func (m *Menu) holder(c wm.Card) *Hub {
	if wm.Card(m.areas) == c || m.areas.Holds(c) {
		return m.areas
	}
	for _, page := range m.pages {
		if page != nil && (wm.Card(page) == c || page.Holds(c)) {
			return page
		}
	}
	return nil
}

// Holds reports whether card c belongs to the menu or a view stacked inside it.
func (m *Menu) Holds(c wm.Card) bool { return m.holder(c) != nil }

// focus broadcasts FocusMsg to areas and cached pages when the menu opens or closes.
func (m *Menu) focus(on bool) tea.Cmd {
	m.shown = on
	cmds := []tea.Cmd{m.send(m.areas, wm.FocusMsg{Focused: on})}
	for _, page := range m.pages {
		// Pages built while the menu was already open already received FocusMsg.
		if page != nil && (!on || !page.shown) {
			cmds = append(cmds, m.send(page, wm.FocusMsg{Focused: on}))
		}
	}
	return tea.Batch(append(cmds, m.follow())...)
}

func (m *Menu) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.FocusMsg:
		return m, m.focus(msg.Focused)
	case wm.ActionMsg:
		switch msg.ID {
		case "menu.in":
			m.in()
			return m, nil
		case "menu.out":
			m.out()
			return m, nil
		}
		return m, m.toKeyed(msg)
	case tea.KeyPressMsg, tea.KeyReleaseMsg, tea.PasteMsg, tea.ClipboardMsg:
		return m, m.toKeyed(msg)
	case tea.MouseMsg:
		return m, m.mouse(msg)
	case wm.Addressed:
		if hub := m.holder(msg.Addressee()); hub != nil {
			return m, tea.Batch(m.send(hub, msg), m.follow())
		}
		return m, nil
	}
	// Broadcast non-addressed messages to areas and all built pages.
	cmds := []tea.Cmd{m.send(m.areas, msg)}
	for _, page := range m.pages {
		if page != nil {
			cmds = append(cmds, m.send(page, msg))
		}
	}
	return m, tea.Batch(append(cmds, m.follow())...)
}

// under returns the Hub under column x and the translated local column, or nil on the divider or an unbuilt page.
func (m *Menu) under(x int) (*Hub, int) {
	switch {
	case m.split == 0:
		return m.keyed(), x
	case x >= m.split:
		return m.page(), x - m.split
	case x >= m.rail:
		return nil, x
	}
	return m.areas, x
}

// mouse routes pointer events to the target pane, focusing on click/wheel and preserving active drags.
func (m *Menu) mouse(msg tea.MouseMsg) tea.Cmd {
	mo := msg.Mouse()
	if held := m.held; held != nil {
		switch msg.(type) {
		case tea.MouseMotionMsg, tea.MouseReleaseMsg:
			if _, released := msg.(tea.MouseReleaseMsg); released || mo.Button == tea.MouseNone {
				m.held = nil
			}
			mo.X -= m.left(held)
			return tea.Batch(m.send(held, relocated(msg, mo)), m.follow())
		}
		m.held = nil
	}
	if m.split == 0 {
		if click, ok := msg.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft && m.keyed().Grabs(mo.X, mo.Y) {
			m.held = m.keyed()
		}
		return m.toKeyed(msg)
	}
	target, x := m.under(mo.X)
	if target == nil {
		return nil
	}
	mo.X = x
	if target != m.keyed() {
		switch msg.(type) {
		case tea.MouseClickMsg, tea.MouseWheelMsg:
		default:
			return nil
		}
		if target == m.areas {
			m.out()
		} else {
			m.in()
		}
	}
	if click, ok := msg.(tea.MouseClickMsg); ok && click.Button == tea.MouseLeft && target.Grabs(mo.X, mo.Y) {
		m.held = target
	}
	return tea.Batch(m.send(target, relocated(msg, mo)), m.follow())
}

// left returns the starting x column of pane in Menu coordinates.
func (m *Menu) left(pane *Hub) int {
	if m.split > 0 && pane != m.areas {
		return m.split
	}
	return 0
}

// Hover updates scrollbar hover state in the pane under (x, y) and clears hover on the previously hovered pane.
func (m *Menu) Hover(x, y int) bool {
	var pane *Hub
	px := x
	if x >= 0 {
		pane, px = m.under(x)
	}
	changed := false
	if m.pointed != nil && m.pointed != pane {
		changed = m.pointed.Hover(-1, -1)
	}
	m.pointed = pane
	if pane != nil {
		changed = pane.Hover(px, y) || changed
	}
	return changed
}

// Tracks reports whether the focused pane tracks all pointer motion.
func (m *Menu) Tracks() bool { return m.keyed().Tracks() }

// Wheels reports whether wheel scrolling at (x, y) scrolls the pane under it.
func (m *Menu) Wheels(x, y int) bool {
	pane, x := m.under(x)
	return pane != nil && pane.Wheels(x, y)
}

// relocated returns a copy of mouse event msg with updated coordinates mo.
func relocated(msg tea.MouseMsg, mo tea.Mouse) tea.Msg {
	switch msg.(type) {
	case tea.MouseClickMsg:
		return tea.MouseClickMsg(mo)
	case tea.MouseReleaseMsg:
		return tea.MouseReleaseMsg(mo)
	case tea.MouseWheelMsg:
		return tea.MouseWheelMsg(mo)
	}
	return tea.MouseMotionMsg(mo)
}

// Title returns the full breadcrumb title for the active pane.
func (m *Menu) Title() string {
	if forms := m.Titles(); len(forms) > 0 {
		return forms[0]
	}
	return ""
}

// Titles returns breadcrumb title variants from longest to shortest without truncating individual titles.
func (m *Menu) Titles() []string {
	names := []string{m.areas.Title()}
	if page := m.page(); m.inside && page != nil {
		names = page.names([]string{m.spec.Areas.Title()})
	}
	if m.trailForms == nil || !slices.Equal(names, m.trailNames) {
		m.trailNames, m.trailForms = names, trails(m.env.Theme.Glyphs, names)
	}
	return m.trailForms
}

func (m *Menu) Glyph() string    { return m.areas.Glyph() }
func (m *Menu) Key() string      { return m.spec.Key }
func (m *Menu) Init() tea.Cmd    { return m.areas.Init() }
func (m *Menu) Selectable() bool { return true }

// Sweeps returns the text of row y in each pane as that pane tells it. The divider between two panes is furniture, so each pane is
// a column of text of its own and a sweep keeps to the pane it began in.
func (m *Menu) Sweeps(y int, spans []wm.Span) []wm.Span {
	if m.split == 0 {
		return m.keyed().Sweeps(y, spans)
	}
	at := len(spans)
	spans = m.areas.Sweeps(y, spans)
	spans = append(spans[:at], wm.Cut(spans[at:], m.rail, math.MaxInt)...)
	page := m.page()
	if page == nil {
		return spans
	}
	at = len(spans)
	spans = page.Sweeps(y, spans)
	for i := at; i < len(spans); i++ {
		spans[i].From += m.split
		if spans[i].To < math.MaxInt-m.split {
			spans[i].To += m.split
		}
	}
	return spans
}

// MinSize returns the menu's opening dimensions using standard dialog sizing rules.
func (m *Menu) MinSize() (int, int) { return dialogSize(m.screen, menuWidth, menuHeight) }

// Contexts returns the menu pane context followed by the focused pane's contexts.
func (m *Menu) Contexts() []string {
	own := MenuAreasContext
	if m.keyed() != m.areas {
		own = MenuPageContext
	}
	return append([]string{own}, m.keyed().Contexts()...)
}

// Answers reports whether menu navigation actions (menu.in, menu.out) apply in the current state.
func (m *Menu) Answers(action string) bool {
	switch action {
	case "menu.in":
		id := m.spec.Area()
		return m.keyed() == m.areas && m.areas.Depth() == 0 && m.spec.Areas.Query() == "" && id != "" && m.pages[id] != nil
	case "menu.out":
		page := m.page()
		if !m.inside || page == nil || page.Depth() > 0 {
			return false
		}
		l, ok := page.Top().(*List)
		return ok && l.idle()
	}
	return m.keyed().Answers(action)
}

func (m *Menu) Hints() []wm.Hint { return m.keyed().Hints() }
func (m *Menu) Raw() bool        { return m.keyed().Raw() }
func (m *Menu) Status() string   { return m.keyed().Status() }

// Typing reports whether keystrokes go to the focused pane's text input.
func (m *Menu) Typing() bool { return wm.TakesText(m.keyed()) }

// Grabs reports whether pressing (x, y) grabs a scrollbar thumb in the pane under it.
func (m *Menu) Grabs(x, y int) bool {
	pane, x := m.under(x)
	return pane != nil && pane.Grabs(x, y)
}

// Animate steps animations in both visible panes.
func (m *Menu) Animate(dt float64) bool {
	moved := m.areas.Animate(dt)
	if page := m.page(); page != nil {
		moved = page.Animate(dt) || moved
	}
	return moved
}

// Awake reports whether any visible pane is animating.
func (m *Menu) Awake() bool {
	page := m.page()
	return m.areas.Awake() || page != nil && page.Awake()
}

// offset returns the horizontal x offset of the focused pane.
func (m *Menu) offset() int {
	if m.keyed() == m.areas {
		return 0
	}
	return m.split
}

func (m *Menu) Cursor() *tea.Cursor {
	c := m.keyed().Cursor()
	if c != nil {
		c.X += m.offset()
	}
	return c
}

// Back handles Escape by stepping back in the focused pane or returning focus from a page to areas.
func (m *Menu) Back() bool {
	pane := m.keyed()
	if pane.Back() {
		return true
	}
	if pane != m.areas {
		m.out()
		return true
	}
	return false
}

// insetX returns the horizontal margin on each side of the divider between panes.
func (m *Menu) insetX() int {
	if m.screen != nil {
		if cols, _ := m.screen(); cols > 0 {
			return space.InsetXAt(cols)
		}
	}
	return m.env.InsetX()
}

// View renders the side-by-side areas rail, divider, and active page, or the focused pane alone on narrow/searched views.
func (m *Menu) View(w, h int) string {
	m.w, m.h = w, h
	page := m.page()
	m.spec.Areas.Rest(m.inside && page != nil)
	if page != nil {
		if l, ok := page.Top().(*List); ok {
			l.Rest(!m.inside)
		}
	}
	m.rail, m.split = 0, 0
	if !m.Rail() {
		return m.keyed().View(w, h)
	}
	t := m.env.Theme
	look := lookOf(t)
	inset := m.insetX()
	divider := inset + ansi.StringWidth(t.Glyphs.Sep) + inset
	rail := min(max(m.spec.Rail(), 1)+space.Lead+litEdge+space.Rail, max((w-divider)/2, 1))
	m.rail, m.split = rail, rail+divider
	left, right := m.areas.View(rail, h), ""
	if page != nil {
		right = page.View(w-m.split, h)
	}
	lefts, rights := strings.Split(left, "\n"), strings.Split(right, "\n")
	need := max(h, len(lefts), len(rights))
	// When either pane overflows h, align the shorter pane to need so both panes' hit-test regions match the outer scrolled coordinates.
	if need > h {
		if len(lefts) < need {
			left = m.areas.View(rail, need)
			lefts = strings.Split(left, "\n")
		}
		if page != nil && len(rights) < need {
			right = page.View(w-m.split, need)
			rights = strings.Split(right, "\n")
		}
	}
	// Reuse cached pane output and only re-composite rows that changed.
	s := &m.sides
	if s.ok && s.w == w && s.h == h && s.rail == rail && s.split == m.split && s.look == look && s.left == left && s.right == right {
		return s.view
	}
	if !s.ok || s.w != w || s.rail != rail || s.split != m.split || s.look != look {
		s.rows = nil
	}
	blank := strings.Repeat(" ", inset)
	rule := blank + lipgloss.NewStyle().Foreground(t.Steel).Render(t.Glyphs.Sep) + blank
	rows := make(map[[2]string]string, need)
	lines := make([]string, max(need, len(lefts), len(rights)))
	for i := range lines {
		var pair [2]string
		if i < len(lefts) {
			pair[0] = lefts[i]
		}
		if i < len(rights) {
			pair[1] = rights[i]
		}
		line, ok := s.rows[pair]
		if !ok {
			line = render.Fit(pair[0], rail) + rule + render.Fit(pair[1], w-m.split)
		}
		rows[pair], lines[i] = line, line
	}
	*s = railShot{ok: true, w: w, h: h, rail: rail, split: m.split, look: look, left: left, right: right, view: strings.Join(lines, "\n"),
		rows: rows}
	return s.view
}
