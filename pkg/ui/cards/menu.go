package cards

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Keymap contexts for a menu: the keys that its areas answer, and the keys that an area's page answers
const (
	MenuAreasContext = "menu.areas"
	MenuPageContext  = "menu.page"
)

// menuWide is a wide menu's narrowest content width, a dialog of 100 columns, which draws its areas down the left beside the visible page.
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
	// sides has the two panes from the last side-by-side drawing
	sides railShot
}

// railShot keeps the areas and the page from the last side-by-side drawing, for the size, the areas' width and the theme, and each row
// composed from the two panes' rows, while both panes read the same.
type railShot struct {
	ok          bool
	w, h, rail  int
	look        look
	left, right string
	view        string
	rows        map[[2]string]string
}

// Window manager interfaces that the menu answers through its focused pane
var _ interface {
	wm.Card
	wm.Keyed
	wm.Glypher
	wm.Statuser
	wm.Cursorer
	wm.Hinter
	wm.Contexter
	wm.Raw
	wm.Selectable
	wm.Sized
	wm.Backer
	wm.Grabber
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

// mouse passes the pointer to the pane under it, moved to that pane's own columns. The divider and its insets belong to neither pane. A
// click in the unfocused pane focuses it first, and other pointer events there are ignored.
func (m *Menu) mouse(msg tea.MouseMsg) tea.Cmd {
	if m.split == 0 {
		return m.toKeyed(msg)
	}
	mo := msg.Mouse()
	target := m.areas
	switch {
	case mo.X >= m.split:
		target = m.page()
		mo.X -= m.split
	case mo.X >= m.rail:
		return nil
	}
	if target == nil {
		return nil
	}
	if target != m.keyed() {
		if _, click := msg.(tea.MouseClickMsg); !click {
			return nil
		}
		if target == m.areas {
			m.out()
		} else {
			m.in()
		}
	}
	return tea.Batch(m.send(target, relocated(msg, mo)), m.follow())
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

// Title returns the areas' title while they have the keys. From a page it returns the back mark and the trail from the areas through every
// view on the page, each named once, with the middle folded when the trail is too long.
func (m *Menu) Title() string {
	page := m.page()
	if !m.inside || page == nil {
		return m.areas.Title()
	}
	return trail(m.env.Theme.Glyphs, page.names([]string{m.spec.Areas.Title()}), m.w)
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

func (m *Menu) Hints() []wm.Hint    { return m.keyed().Hints() }
func (m *Menu) Raw() bool           { return m.keyed().Raw() }
func (m *Menu) Status() string      { return m.keyed().Status() }
func (m *Menu) Grabs(x, y int) bool { return m.keyed().Grabs(x-m.offset(), y) }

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

// View returns the areas down a wide menu's left side while nothing is searched, then a divider, then the visible page. Otherwise it
// returns the focused pane alone. The areas pane's width is the longest name's width plus a pane's margins: the mark column and its blank
// before the names, and the scrollbar's rail after them. The divider has the inset on each side, and the page pane starts with its mark
// column after the inset, like a pane after a frame's border. The selected row is lit in the focused pane and only marked in the other
// pane.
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
	divider := space.InsetX + 1 + space.InsetX
	rail := min(max(m.spec.Rail(), 1)+space.Lead+space.Rail, max((w-divider)/2, 1))
	m.rail, m.split = rail, rail+divider
	left, right := m.areas.View(rail, h), ""
	if page != nil {
		right = page.View(w-m.split, h)
	}
	// Unchanged panes draw nothing, and a pane that changed in one row, such as its note's spinner, composes only that row
	s := &m.sides
	if s.ok && s.w == w && s.h == h && s.rail == rail && s.look == look && s.left == left && s.right == right {
		return s.view
	}
	if !s.ok || s.w != w || s.rail != rail || s.look != look {
		s.rows = nil
	}
	inset := strings.Repeat(" ", space.InsetX)
	rule := inset + lipgloss.NewStyle().Foreground(t.Steel).Render(t.Glyphs.Sep) + inset
	lefts, rights := strings.Split(left, "\n"), strings.Split(right, "\n")
	rows := make(map[[2]string]string, h)
	lines := make([]string, h)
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
			line = render.Fit(pair[0], rail, t) + rule + render.Fit(pair[1], w-m.split, t)
		}
		rows[pair], lines[i] = line, line
	}
	*s = railShot{ok: true, w: w, h: h, rail: rail, look: look, left: left, right: right, view: strings.Join(lines, "\n"), rows: rows}
	return s.view
}
