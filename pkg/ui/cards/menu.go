package cards

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts for a menu: the keys that its areas answer, and the keys that an area's page answers
const (
	MenuAreasContext = "menu.areas"
	MenuPageContext  = "menu.page"
)

// menuWide is the narrowest content width at which a menu draws its areas down the left beside the visible page.
const menuWide = 96

// menuWidth and menuHeight are a menu's columns and rows on a screen with room to spare around it.
const menuWidth, menuHeight = 128, 36

// MenuSpec describes a menu: the areas to pick from and each area's page.
type MenuSpec struct {
	Key string
	// Areas is a pick list, drawn down a wide menu's left side, and in full when the menu is narrow or searched
	Areas *List
	// Area returns the area id on the selected row in Areas. A row without an area, such as a search result, returns empty text
	Area func() string
	// Page returns an area's page, requested when the area first comes into view. An area without a page returns nil
	Page func(id string) (*Hub, tea.Cmd)
	// Rail returns the width of the longest area name or heading. The areas beside a page take that width plus a pane's margins
	Rail func() int
}

// Menu is a dialog of areas, each with its own page. A wide menu shows the areas down the left beside the selected area's page, and a
// narrow menu, or one with a search typed, shows one pane at a time. Moving through the areas shows each page immediately, enter or →
// focuses the page, and esc or ← focuses the areas again.
type Menu struct {
	env    *Env
	spec   MenuSpec
	screen func() (int, int)
	// areas is the areas list's hub, where a view opened on a search result stacks over the found rows
	areas *Hub
	// pages has the pages built so far by area id. An area without a page maps to nil
	pages map[string]*Hub
	// view is the area with the visible page, and want is an area to put the areas' cursor on once their rows include it
	view, want string
	// inside reports whether the visible page has the keys
	inside bool
	// direct reports whether the user came straight to one job and did nothing else in the menu since
	direct bool
	shown  bool
	w, h   int
	// rail is the areas pane's width at the last paint, and split is the page pane's first column, after the divider and its insets. Both
	// are zero while one pane filled the menu
	rail, split int
	// held is the pane with a control that a press grabbed, such as a scrollbar's thumb, and it gets every move until the button comes
	// up, wherever the pointer goes. pointed is the pane under the pointer at its last move. Each is nil while no pane fits.
	held, pointed *Hub
	// sides has the two panes from the last side-by-side drawing
	sides railShot
	// trailNames has the views' names behind the last title forms, and trailForms has those forms
	trailNames []string
	trailForms []string
}

// railShot keeps the areas and the page from the last side-by-side drawing, for the size, the areas' width, the page's first column, which
// moves with the divider's inset, and the theme, and each row composed from the two panes' rows, while both panes read the same.
type railShot struct {
	ok                bool
	w, h, rail, split int
	look              look
	left, right       string
	view              string
	rows              map[[2]string]string
}

// Window manager interfaces that the menu answers through its focused pane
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

// NewMenu builds a menu over its areas, sized from the screen under it, with the areas focused.
func NewMenu(env *Env, spec MenuSpec, screen func() (int, int)) *Menu {
	m := &Menu{env: env, spec: spec, screen: screen, pages: map[string]*Hub{}}
	m.areas = NewHub(env, spec.Key, spec.Areas, screen)
	m.areas.menu = m
	return m
}

// Home returns the areas list's hub, where a view opened on a search result stacks over the found rows.
func (m *Menu) Home() *Hub { return m.areas }

// Rail reports whether the areas are drawn down the left now: the menu is wide and nothing is searched. The areas list reads it to choose
// its columns.
func (m *Menu) Rail() bool {
	return m.wide() && m.areas.Depth() == 0 && m.spec.Areas.Query() == ""
}

// wide reports whether the menu is wide enough to show its areas beside a page, judged by its opening size before its first paint.
func (m *Menu) wide() bool {
	w := m.w
	if w == 0 {
		w, _ = m.MinSize()
	}
	return w >= menuWide
}

// Go brings the area's page into view and builds it when needed. Inside focuses the page, otherwise the areas stay focused.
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

// Search searches the areas for the words, like typing them into the areas, and focuses the areas.
func (m *Menu) Search(words string) tea.Cmd {
	cmd := m.areas.PopTo(m.spec.Areas)
	m.out()
	l := m.spec.Areas
	before := l.Query()
	l.bar.Close()
	l.Filter(words)
	return tea.Batch(cmd, l.searchedSince(before))
}

// Drop forgets the area's page, so it is built again the next time it comes into view, such as to open it with another argument.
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
	// The page leaves the screen permanently, so its views' work stops
	return m.send(page, wm.FocusMsg{})
}

// DropOthers forgets every area's page except the visible one, so each is built again the next time it comes into view, such as after their
// content changed under them all.
func (m *Menu) DropOthers() tea.Cmd {
	var cmds []tea.Cmd
	for id := range m.pages {
		if id != m.view {
			cmds = append(cmds, m.Drop(id))
		}
	}
	return tea.Batch(cmds...)
}

// Page returns the area's built page, nil before it is built.
func (m *Menu) Page(id string) *Hub { return m.pages[id] }

// Direct says that the user came straight to one job. It clears the moment they do anything else in the menu (move in the areas, open
// another view).
func (m *Menu) Direct() { m.direct = true }

// page returns the visible page, nil when no page is visible.
func (m *Menu) page() *Hub { return m.pages[m.view] }

// keyed returns the focused pane: the visible page once focused, otherwise the areas.
func (m *Menu) keyed() *Hub {
	if page := m.page(); m.inside && page != nil {
		return page
	}
	return m.areas
}

// shows reports whether the hub is on screen: the areas' hub while the menu shows, and a page while it is also the visible page.
func (m *Menu) shows(h *Hub) bool {
	return m.shown && (h == m.areas || h == m.page())
}

// home is the way out from a menu hub's first view: from a page the areas get the keys back, and from the areas the menu closes.
func (m *Menu) home(h *Hub) tea.Cmd {
	if h == m.areas {
		return wm.RequestDismissOf(m)
	}
	m.out()
	return nil
}

// in focuses the visible page.
func (m *Menu) in() {
	if m.page() != nil {
		m.inside, m.direct = true, false
	}
}

// out focuses the areas.
func (m *Menu) out() { m.inside, m.direct = false, false }

// show makes the area's page visible. The first time, it builds the page and tells the page that it shows. A page built before hears that
// it shows again when it becomes visible again, because nothing told it that it left: the work it does while visible, such as reading rows
// again every few seconds, stopped when another page came into view, and resumes now.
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

// point puts the areas' cursor on the area's row and reports whether a row has the area.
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

// follow shows the selected area's page while the cursor moves through the areas, or puts the cursor on the requested area once the rows
// include it.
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

// send passes a message to a menu hub.
func (m *Menu) send(h *Hub, msg tea.Msg) tea.Cmd {
	_, cmd := h.Update(msg)
	return cmd
}

// toKeyed passes a message to the focused pane, and the page follows the areas' cursor.
func (m *Menu) toKeyed(msg tea.Msg) tea.Cmd {
	cmd := m.send(m.keyed(), msg)
	return tea.Batch(cmd, m.follow())
}

// holder returns the menu hub that is c or contains c, and nil when no hub does.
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

// Reports whether the card is one of the menu's hubs or a view stacked on one
func (m *Menu) Holds(c wm.Card) bool { return m.holder(c) != nil }

// Coming on screen tells the areas and every page built that they show. Leaving it tells them all they closed
func (m *Menu) focus(on bool) tea.Cmd {
	m.shown = on
	cmds := []tea.Cmd{m.send(m.areas, wm.FocusMsg{Focused: on})}
	for _, page := range m.pages {
		// A page built while the menu showed heard about it then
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
	// Anything else is news for every part of the menu
	cmds := []tea.Cmd{m.send(m.areas, msg)}
	for _, page := range m.pages {
		if page != nil {
			cmds = append(cmds, m.send(page, msg))
		}
	}
	return m, tea.Batch(append(cmds, m.follow())...)
}

// under returns the pane under column x at the last paint and x in that pane's own columns. While one pane fills the menu, that pane is the
// focused pane. The divider and its insets belong to neither pane, so there it returns nil. It also returns nil over a page that is not
// built yet.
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

// mouse passes the pointer to the pane under it, moved to that pane's own columns. A click or a wheel turn in the unfocused pane focuses it
// first, because the turn moves that pane's cursor, which only the focused pane lights. A drag that a pane grabbed stays with that pane,
// over the other pane and past the menu's edges, until the button comes up.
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

// left returns the pane's first column at the last paint: the page's column after the divider while the panes show side by side, and
// zero otherwise.
func (m *Menu) left(pane *Hub) int {
	if m.split > 0 && pane != m.areas {
		return m.split
	}
	return 0
}

// Hover passes the pointer to the pane under it, in that pane's own columns, and tells the pane it left that it is gone. Each pane lights
// its own scrollbars. It reports whether either pane's look changed.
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

// Tracks reports whether the focused pane follows every pointer move.
func (m *Menu) Tracks() bool { return m.keyed().Tracks() }

// Wheels reports whether a wheel turn at the cell scrolls one of the panes in the menu pane under it.
func (m *Menu) Wheels(x, y int) bool {
	pane, x := m.under(x)
	return pane != nil && pane.Wheels(x, y)
}

// relocated returns a mouse message like msg, moved to another position.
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

// Title returns the areas' title while they have the keys. From a page it returns the back mark and the full trail from the areas through
// every view on the page, each named once.
func (m *Menu) Title() string {
	if forms := m.Titles(); len(forms) > 0 {
		return forms[0]
	}
	return ""
}

// Titles returns the menu's title forms, longest first (wm.Titled): the areas' title while they have the keys, and from a page the full
// trail, then the trail through its last views down to the top view's name alone, with every view's name whole. The forms are made again only
// after the names changed.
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

// MinSize opens the menu at full size, centered on a large screen and covering a small one, by the same rule that a hub uses.
func (m *Menu) MinSize() (int, int) { return dialogSize(m.screen, menuWidth, menuHeight) }

// Contexts returns the focused pane's keymap contexts, after the menu's own context for that pane.
func (m *Menu) Contexts() []string {
	own := MenuAreasContext
	if m.keyed() != m.areas {
		own = MenuPageContext
	}
	return append([]string{own}, m.keyed().Contexts()...)
}

// Answers reports whether the menu uses the action: → only on an area with a page and an empty search, and ← only from a page's first view
// when it is an idle list without typed text, a question, a key capture or an open cell. The focused pane answers every other action.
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

// Typing reports whether letters and numbers typed now go into the focused pane's text (wm.Typer).
func (m *Menu) Typing() bool { return wm.TakesText(m.keyed()) }

// Grabs reports whether a press at the cell grabs a scrollbar's thumb in the pane under it, focused or not, because the press focuses that
// pane and the drag after it goes there.
func (m *Menu) Grabs(x, y int) bool {
	pane, x := m.under(x)
	return pane != nil && pane.Grabs(x, y)
}

// Animate steps the visible hubs' motion: the areas and the page beside them.
func (m *Menu) Animate(dt float64) bool {
	moved := m.areas.Animate(dt)
	if page := m.page(); page != nil {
		moved = page.Animate(dt) || moved
	}
	return moved
}

// Keeps the frames coming while a hub in sight moves
func (m *Menu) Awake() bool {
	page := m.page()
	return m.areas.Awake() || page != nil && page.Awake()
}

// offset returns the focused pane's first column.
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

// Back handles esc while the focused pane takes typing and has no own step back: a pane's view closes, a page's first view gives the keys
// back to the areas, and the areas let the menu close.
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

// insetX returns the number of blank columns on each side of the divider between the areas and the page: the inset that the window
// manager keeps inside a frame's border on this terminal.
func (m *Menu) insetX() int {
	if m.screen != nil {
		if cols, _ := m.screen(); cols > 0 {
			return space.InsetXAt(cols)
		}
	}
	return m.env.InsetX()
}

// View returns the areas down a wide menu's left side while nothing is searched, then a divider, then the visible page. Otherwise it
// returns the focused pane alone. The areas pane's width is the longest name's width plus a pane's margins: the mark column and its blank
// before the names, and the blank after them and the scrollbar's rail. The divider has the frame's inset on each side, so the areas pane's
// scrollbar and the page pane's mark column and lit rows keep that inset from it, like a pane after a frame's border. A menu narrower
// than menuWide drops the areas pane and the divider whole and shows one pane. The selected row is lit in the focused pane and only marked
// in the other pane.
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
	// Unchanged panes draw nothing, and a pane that changed in one row, such as its note's spinner, composes only that row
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
