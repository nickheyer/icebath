package cards

import (
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// ListSpec describes a table panel that an extension builds. Its rows and details are read again only when something may have changed them.
// That happens when a card took a message other than the list's own cursor or scroll moves, when the list gained the focus, when its filter
// changed, when it was refreshed, or, for cells that follow the clock, when a second passed since the last read.
type ListSpec struct {
	Title, Glyph, Key string
	// Context is the keymap context for the list's own actions
	Context string
	// Shared has the keymap contexts active on every row besides Context, including the input row
	Shared []string
	// Primary is the action that a click on the selected row runs
	Primary string
	Columns []render.Column
	// Rows returns the table's rows. Returning the same slice again says that nothing changed: neither the rows nor the Group, Detail and
	// Words results for them, so the list keeps its sifting, measuring and painting without looking at a cell, which keeps a long list
	// quick. A spec that changes rows returns them in another slice and never changes a returned row in place. Rows read again with the
	// same cells keep their measuring and painting
	Rows    func() [][]string
	Detail  func(i int) []string
	Actions map[string]func(l *List, i int) tea.Cmd
	// Free marks the actions that apply without a row under the cursor
	Free map[string]bool
	// Hints returns the buttons for the cursor's row, -1 when there is no row, and enter presses the first button. When nil, every action
	// in the context is a button
	Hints   func(l *List, i int) []wm.Hint
	Empty   func() string
	OnFocus func(l *List) tea.Cmd
	// Follow keeps the cursor on the newest row while it sits there
	Follow bool
	// Status returns the frame's trailer text, before the hidden row counts of a scrolled table
	Status func() string
	// Banner returns the line along the list's bottom while there is something to report, such as rows that failed to load. The list keeps
	// rows along its bottom for the banner, so nothing moves when it comes and goes
	Banner func() string
	// Typed takes text typed or pasted while the table has the keys: an unbound printable key or a paste
	Typed func(l *List, text string, pasted bool) tea.Cmd
	// Quick runs on a digit that picks one of the first ten visible rows, which show their digits
	Quick func(l *List, i int) tea.Cmd
	// Input is a row that takes typing in place while the cursor sits on it. A table without such a row leaves it nil
	Input *ListInput
	// Yield lists the columns that give way, first to last, when the width cannot fit every column at a readable width
	Yield []int
	// Searched runs when the search words change: when a search starts, when its words change, or when the search clears
	Searched func(l *List, query string) tea.Cmd
	// Pick makes a pick list: typing filters it from the first key, and enter runs Primary on the highlighted row
	Pick bool
	// Intro returns the lines above the rows about the list, such as the item being chosen, wrapped to the width
	Intro func() []string
	// Group returns row i's group heading, and consecutive rows with one heading sit under it. Empty text means the row has no heading. A
	// filter drops the headings
	Group func(i int) string
	// Words returns extra words that the filter reads for row i besides its cells, such as a description that the row does not show
	Words func(i int) string
	// Layout returns the current columns, for a list with columns that change with its content, such as during a search. When nil, the
	// list uses Columns
	Layout func() []render.Column
}

// ListInput is a list row that takes typing instead of the table keys while the cursor sits on it.
type ListInput struct {
	// Row reports whether row i is the typed row
	Row func(i int) bool
	// Col is the text's column
	Col int
	// Contexts has the keymap contexts active on the row before the cell keys, and their actions run from the spec's Actions
	Contexts []string
	// Done receives the trimmed text on the apply key
	Done func(l *List, text string) tea.Cmd
	// Runs on the cancel key, which clears the text when nil
	Cancel func(l *List) tea.Cmd
}

// fitKey is the visible columns' fitting state: the width, the rows' version and the spec's columns.
type fitKey struct {
	w        int
	ver, all uint64
}

// List is a table card with a filter bar, a detail pane and keymap actions, which an extension drives through its spec.
type List struct {
	*lister
	// searched runs when the search words change, and it is nil when the list's owner ignores them
	searched func(l *List, query string) tea.Cmd
	// all has every spec column, and allRows returns rows with every column. The table shows the columns that fit
	all     []render.Column
	allRows func() [][]string
	yield   []int
	// keep has the spec's visible columns at the last paint, and inputCol is the typed row's column among them
	keep     []int
	inputCol int
	pick     bool
	// fitted reports whether the visible columns depend on the width: some yield, or some have sentences shown in full or not at all
	fitted bool
	// layout returns the current columns and stays nil while the columns are fixed, and allRev is the spec columns' revision
	layout func() []render.Column
	allRev uint64
	// full has the last read rows with every column, which a search reads for hidden columns
	full rowSet
	// cells has every row's visible cells, last cut from the full rows, and cellsFor is the visible columns' revision at that cut
	cells    [][]string
	cellsFor uint64
	// recut makes the next row read cut the read rows again instead of reading them, for columns that appeared or disappeared
	recut bool
	// kept has the columns from the last fitting, and keptOf is that fitting's state
	kept   []int
	keptOK bool
	keptOf fitKey
	// watched redraws the list with others while it is on a hub, and left reports whether the hub said that the list left since it last showed
	watched []*Watched
	left    bool
	// firsts has each row's lower case first word cell, which picking the best match reads, firstsRead marks the read cells, and firstsOf
	// is the rows' version at the read
	firsts     []string
	firstsRead []bool
	firstsOf   uint64
}

// Watched has lists for a page to redraw whenever their content changes. Each list stays watched from its addition until its hub says that
// it left, so a page never keeps or draws closed views' lists. A list still on a hub that shows again, like a menu's pages, draws again the
// moment it is visible again, and with the others after that.
type Watched struct {
	lists []*List
}

// Add draws the list again with the others, starting now.
func (w *Watched) Add(list *List) {
	if !slices.Contains(list.watched, w) {
		list.watched = append(list.watched, w)
	}
	if !slices.Contains(w.lists, list) {
		w.lists = append(w.lists, list)
	}
}

// Refresh recomputes every watched list's rows.
func (w *Watched) Refresh() {
	for _, list := range slices.Clone(w.lists) {
		list.Refresh()
	}
}

// Lists returns the watched lists in the order they were added.
func (w *Watched) Lists() []*List {
	return slices.Clone(w.lists)
}

// Closed runs when the list's hub says that the list left, and the watchers that redrew it with other lists forget it.
func (l *List) Closed() tea.Cmd {
	for _, w := range l.watched {
		w.lists = slices.DeleteFunc(w.lists, func(have *List) bool { return have == l })
	}
	l.left = len(l.watched) > 0
	return nil
}

// Window manager interfaces that the list answers through its table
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
	wm.Answerer
	wm.Animator
	wm.Waker
	Closer
} = (*List)(nil)

// NewList builds the table from the spec, and each action receives the list and the cursor's row.
func NewList(env *Env, spec ListSpec) *List {
	l := &List{lister: &lister{env: env, title: spec.Title, glyph: spec.Glyph, id: spec.Key, ctx: spec.Context, primary: spec.Primary, cols: spec.Columns, rows: spec.Rows, detail: spec.Detail, free: spec.Free, empty: spec.Empty, follow: spec.Follow},
		all: spec.Columns, allRows: spec.Rows, yield: spec.Yield, pick: spec.Pick}
	l.bar.pinned = spec.Pick
	l.intro, l.group, l.words = spec.Intro, spec.Group, spec.Words
	l.layout = spec.Layout
	l.fitted = len(spec.Yield) > 0 || spec.Layout != nil || slices.ContainsFunc(spec.Columns, func(c render.Column) bool { return c.Whole })
	if l.fitted && spec.Rows != nil {
		l.lister.rows = l.shownRows
		// A search also reads the hidden columns' cells, because a row's content does not change with the width
		l.words = func(i int) string {
			var said []string
			// The rows read for this search, with all their columns
			if i < len(l.full.rows) {
				for c, cell := range l.full.rows[i] {
					if !l.Shows(c) {
						said = append(said, ansi.Strip(cell))
					}
				}
			}
			if spec.Words != nil {
				said = append(said, spec.Words(i))
			}
			return strings.Join(said, " ")
		}
	}
	l.actions = make(map[string]func(*lister, int) tea.Cmd, len(spec.Actions))
	for id, fn := range spec.Actions {
		l.actions[id] = func(_ *lister, i int) tea.Cmd { return fn(l, i) }
	}
	if spec.OnFocus != nil {
		l.onFocus = func(*lister) tea.Cmd { return spec.OnFocus(l) }
	}
	if spec.Hints != nil {
		l.hints = func(_ *lister, i int) []wm.Hint { return spec.Hints(l, i) }
	}
	l.status, l.banner, l.shared = spec.Status, spec.Banner, spec.Shared
	l.searched = spec.Searched
	if spec.Typed != nil {
		l.typed = func(_ *lister, text string, pasted bool) tea.Cmd { return spec.Typed(l, text, pasted) }
	}
	if spec.Quick != nil {
		l.quick = func(_ *lister, i int) tea.Cmd { return spec.Quick(l, i) }
	}
	if in := spec.Input; in != nil {
		l.inputCol = in.Col
		l.input = &rowInput{row: in.Row, col: in.Col, ctxs: in.Contexts}
		if in.Done != nil {
			l.input.done = func(_ *lister, text string) tea.Cmd { return in.Done(l, text) }
		}
		if in.Cancel != nil {
			l.input.cancel = func(*lister) tea.Cmd { return in.Cancel(l) }
		}
	}
	return l
}

// Update passes the message to the table and keeps the list as the window manager's card. A pick list picks from its filter bar and moves
// the cursor to the row with the first cell that best matches the typed text.
func (l *List) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	l.count(msg)
	// A list that is visible again after its hub said that it left missed the changes in the meantime: it reads its rows now, and draws
	// again with its fellow watched lists after this
	if focus, ok := msg.(wm.FocusMsg); ok && focus.Focused && l.left {
		l.left = false
		for _, w := range l.watched {
			w.Add(l)
		}
		l.refresh()
	}
	before := l.bar.Query()
	card, cmd := l.update(msg)
	return card, tea.Batch(cmd, l.searchedSince(before))
}

// count counts the message before the list takes it. A message that the list answers draws it again, and any message except the list's own
// cursor or scroll moves may have changed every card's content, which the cards read again the next time they are drawn.
func (l *List) count(msg tea.Msg) {
	switch msg.(type) {
	case wm.FocusMsg, wm.ActionMsg, tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg, tea.MouseClickMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg,
		tea.MouseWheelMsg, keys.ChangedMsg:
		l.rev++
	}
	if !l.moves(msg) {
		Stir()
	}
}

// searchedSince returns the owner's command for changed search words, nil when the words did not change.
func (l *List) searchedSince(before string) tea.Cmd {
	if l.searched == nil || l.bar.Query() == before {
		return nil
	}
	return l.searched(l, l.bar.Query())
}

func (l *List) update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if l.pick {
		before := l.bar.Query()
		defer func() {
			if q := l.bar.Query(); q != before && q != "" {
				l.refresh()
				l.selectBest(strings.ToLower(q))
			}
		}()
		switch m := msg.(type) {
		case wm.ActionMsg:
			if m.ID == "search.accept" {
				return l, l.act(l.entered())
			}
		case wm.FocusMsg:
			_, cmd := l.lister.Update(msg)
			if m.Focused {
				l.bar.Open()
			}
			return l, cmd
		}
	}
	_, cmd := l.lister.Update(msg)
	return l, cmd
}

// entered returns the action that enter runs in a pick list: the first shown button for the cursor's row, which is lit, otherwise the
// primary action.
func (l *List) entered() string {
	if l.hints != nil {
		if hints := l.hints(l.lister, l.index()); len(hints) > 0 {
			return hints[0].Action
		}
	}
	return l.primary
}

// Answers reports whether the list uses the keymap action. An action in the list's own context that applies without a selected row always
// counts when the list has it. Another action in that context counts only while the list shows its button, or, for a list without its own
// buttons, while the list has that action and a row for it. Every action outside the context counts. A key with an unused action goes to
// the next action bound to that key, such as the filter's text keys.
func (l *List) Answers(id string) bool {
	if l.ctx == "" {
		return true
	}
	if a, ok := l.env.Keys.Action(id); !ok || a.Context != l.ctx {
		return true
	}
	// An action that applies without a selected row, such as adding a row, applies on every row, whether or not its button shows
	if _, has := l.actions[id]; has && l.free[id] {
		return true
	}
	if l.hints != nil {
		for _, hint := range l.hints(l.lister, l.index()) {
			if hint.Action == id {
				return true
			}
		}
		return false
	}
	_, has := l.actions[id]
	return has && (l.free[id] || l.index() >= 0)
}

// selectBest puts the cursor on the shown row with a first word cell that equals the query, otherwise starts with it, otherwise has a word
// starting with it. A cell with only a mark, such as the mark before the current choice, does not count as a word cell.
func (l *List) selectBest(q string) {
	// A row's first word cell is read once per rows version, so a key typed into a long list reads none of these cells again
	if l.firstsOf != l.data.ver || len(l.firsts) != len(l.data.rows) {
		l.firsts, l.firstsRead, l.firstsOf = make([]string, len(l.data.rows)), make([]bool, len(l.data.rows)), l.data.ver
	}
	best, rank := -1, 4
	for at, i := range l.shown {
		if i >= len(l.data.rows) || len(l.data.rows[i]) == 0 {
			continue
		}
		if !l.firstsRead[i] {
			for _, cell := range l.data.rows[i] {
				if c := strings.ToLower(strings.TrimSpace(ansi.Strip(cell))); strings.ContainsFunc(c, unicode.IsLetter) || strings.ContainsFunc(c, unicode.IsDigit) {
					l.firsts[i] = c
					break
				}
			}
			l.firstsRead[i] = true
		}
		first := l.firsts[i]
		r := 3
		switch {
		case first == q:
			r = 0
		case strings.HasPrefix(first, q):
			r = 1
		case strings.Contains(" "+first, " "+q):
			r = 2
		}
		if r < rank {
			best, rank = at, r
		}
	}
	if best >= 0 && rank < 3 {
		l.sel = best
		l.rev++
	}
}

// Picks reports whether the list is a pick list.
func (l *List) Picks() bool { return l.pick }

// yieldFloor is the narrowest width that a flex column keeps before the yielding columns give way.
const yieldFloor = 16

// View paints the columns that fit the text width: a column of sentences only where all its cells show whole, then the yielding columns,
// which give way first to last. The rows are read before the columns are fitted to them, and the rows for the fitting columns are cut from
// those rows. The text width leaves the scrollbar's rail clear whether or not a scrollbar shows, so the columns stay still when one comes
// and goes.
func (l *List) View(w, h int) string {
	if !l.fitted {
		return l.lister.View(w, h)
	}
	if l.layout != nil {
		if cols := l.layout(); !slices.Equal(cols, l.all) {
			l.all, l.keep = cols, nil
			l.allRev++
		}
	}
	l.fresh()
	if keep := l.fit(textWidth(w)); !slices.Equal(keep, l.keep) {
		l.keep = keep
		l.cols = make([]render.Column, len(keep))
		for i, c := range keep {
			l.cols[i] = l.all[c]
		}
		if l.input != nil {
			l.input.col = slices.Index(keep, l.inputCol)
		}
		l.colsRev++
		l.recut, l.resift = true, true
		l.refresh()
	}
	return l.lister.View(w, h)
}

// fit returns the spec's columns to show in cells w columns wide: all while each keeps a readable width, otherwise fewer. A column of
// sentences goes first, the last such column before the others, once the width cannot fit all its cells whole. Then the yielding columns
// go, in their order. The cells are those measured when the rows were read, and the columns are fitted again only for another width, other
// cells or other columns.
func (l *List) fit(w int) []int {
	key := fitKey{w: w, ver: l.full.ver, all: l.allRev}
	if l.keptOK && l.keptOf == key {
		return l.kept
	}
	// Every column starts at its natural width: a column of sentences whole, and the other columns capped at their limits
	whole := make([]render.Column, len(l.all))
	for i, c := range l.all {
		whole[i] = render.Column{Title: c.Title}
	}
	natural := render.Widest(whole, l.full.widths)
	for i, c := range l.all {
		if c.Whole {
			continue
		}
		if c.Max > 0 {
			natural[i] = min(natural[i], c.Max)
		}
		if c.Flex > 0 {
			natural[i] = min(natural[i], yieldFloor)
		}
	}
	keep := make([]int, len(l.all))
	for i := range keep {
		keep[i] = i
	}
	room := func() int {
		n := 0
		for _, c := range keep {
			n += natural[c]
		}
		return n + render.ColumnGap*(len(keep)-1)
	}
	for i := len(l.all) - 1; i >= 0 && room() > w && len(keep) > 1; i-- {
		if l.all[i].Whole {
			keep = slices.DeleteFunc(keep, func(k int) bool { return k == i })
		}
	}
	for _, c := range l.yield {
		if room() <= w || len(keep) <= 1 {
			break
		}
		keep = slices.DeleteFunc(keep, func(k int) bool { return k == c })
	}
	l.kept, l.keptOf, l.keptOK = keep, key, true
	return keep
}

// Cut reports whether the table cuts row i's cell in spec column c, because the column is narrower than the cell. The row's detail then
// shows the full cell.
func (l *List) Cut(i, c int) bool {
	if len(l.keep) > 0 {
		if c = slices.Index(l.keep, c); c < 0 {
			return false
		}
	}
	return l.lister.cut(i, c)
}

// Shows reports whether spec column c was visible at the last paint. Before the first paint, every column counts as visible.
func (l *List) Shows(c int) bool {
	return len(l.keep) == 0 || slices.Contains(l.keep, c)
}

// shownRows returns every spec row's visible cells: the rows read again, or the read rows when only the visible columns changed. It cuts
// them again only when either changed, so rows that the spec reports unchanged come back as the same rows cut before.
func (l *List) shownRows() [][]string {
	drift := rowsSame
	if l.recut {
		l.recut = false
	} else {
		drift = l.full.take(l.allRows())
	}
	if len(l.keep) == 0 || len(l.keep) == len(l.all) {
		return l.full.rows
	}
	if drift == rowsSame && l.cells != nil && l.cellsFor == l.colsRev {
		return l.cells
	}
	out := make([][]string, len(l.full.rows))
	for i, r := range l.full.rows {
		cells := make([]string, len(l.keep))
		for j, c := range l.keep {
			if c < len(r) {
				cells[j] = r[c]
			}
		}
		out[i] = cells
	}
	l.cells, l.cellsFor = out, l.colsRev
	return out
}

// Filter opens the filter bar with the text, and narrows the rows to the rows that contain it.
func (l *List) Filter(text string) {
	l.bar.Open()
	l.bar.input().Insert(text)
	l.rev++
	l.refresh()
}

// Filtered reports whether the filter narrows the rows.
func (l *List) Filtered() bool { return l.bar.Query() != "" }

// Query returns the filter's text.
func (l *List) Query() string { return l.bar.Query() }

// Found returns the filter's shown rows as row indexes, every row while nothing is searched.
func (l *List) Found() []int { return slices.Clone(l.shown) }

// Retitle renames the list, which its hub then uses in its trail, after its content was renamed.
func (l *List) Retitle(title string) { l.title = title }

// Refresh recomputes the rows now.
func (l *List) Refresh() { l.refresh() }

// Index returns the cursor's row as a row index, -1 when there is no row.
func (l *List) Index() int { return l.index() }

// Select moves the cursor to row i and reports whether the filter shows that row.
func (l *List) Select(i int) bool { return l.selectRow(i) }

// Move moves the cursor by d rows within the filter's shown rows.
func (l *List) Move(d int) {
	l.sel = min(max(l.sel+d, 0), max(len(l.shown)-1, 0))
	l.rev++
}

// DetailShown reports whether the selected row's detail pane is open.
func (l *List) DetailShown() bool { return l.detailShown() }

// Typed returns the input row's typed text so far.
func (l *List) Typed() string {
	if l.input == nil {
		return ""
	}
	return l.input.text
}

// SetTyped replaces the input row's text.
func (l *List) SetTyped(text string) {
	if l.input != nil {
		l.input.text = text
		l.rev++
	}
}

// ToggleDetail opens the selected row's detail pane when it is closed, and closes it when it is open.
func (l *List) ToggleDetail() tea.Cmd { return toggleDetail(l.lister, l.index()) }

// Rows returns the list's row count at width w: its opening rows, the filter field and its gap, the head, every row under the head with
// the headings between them, the detail pane under its rule, and the rows along the bottom.
func (l *List) Rows(w int) int {
	l.fresh()
	if len(l.data.rows) == 0 {
		return hubLeast
	}
	n := len(l.opening(w)) + 1 + space.Gap + render.Head(l.table()) + len(l.flow())
	if pane := l.paneRows(w, 2*detailRows); pane > 0 {
		n += ruled + pane
	}
	return n + len(l.foot(w))
}

// detailRows is the row limit that a list leaves under its table for the highlighted row's detail when it sizes itself.
const detailRows = 8

// Capture takes the next pressed key, under the asking text, and passes its chord to done.
func (l *List) Capture(asking string, done func(chord string) tea.Cmd) {
	l.asking = asking
	l.capture = func(_ *lister, chord string) tea.Cmd { return done(chord) }
	l.rev++
}

// Confirm asks a question along the list's bottom, and its act runs yes.
func (l *List) Confirm(q Question, yes func() tea.Cmd) { l.confirm(q, yes) }

// Rest marks the selected row instead of lighting it while on, for a list that does not have the keys now.
func (l *List) Rest(on bool) {
	if l.rest != on {
		l.rest = on
		l.rev++
	}
}

// idle reports whether the list ignores typing now: it has no question, key capture, typed cell or row, or filter text.
func (l *List) idle() bool {
	return l.ask == nil && l.capture == nil && l.edit == nil && !l.typing() && l.Query() == ""
}
