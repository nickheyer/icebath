package cards

import (
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Question is a question asked before an act: its text, the word on the act's button, and whether the act deletes something permanently.
type Question struct {
	Text, Verb string
	Deletes    bool
}

// question is a question asked along the bottom of a list or a page, with the function that its act runs.
type question struct {
	Question
	yes func() tea.Cmd
}

// hints returns the question's buttons: the act on the yes key, then the way out.
func (q *question) hints() []wm.Hint {
	return []wm.Hint{{Action: "confirm.yes", Label: q.Verb}, {Action: "confirm.no", Label: lang.T("cancel")}}
}

// lines returns the question wrapped to the text width at width w and set at the text column, in the bad color only when its act deletes
// something permanently.
func (q *question) lines(w int, t theme.Theme) []string {
	paint := func(text string) string { return render.Paint(lipgloss.NewStyle().Foreground(t.Text), text) }
	if q.Deletes {
		paint = func(text string) string { return render.Bad(text, t) }
	}
	var out []string
	for _, part := range wrapWords(q.Text, textWidth(w)) {
		out = append(out, lined(paint(part), w))
	}
	return out
}

// rowInput is a row that takes typing in place while the cursor sits on it, so the table keys make way for the text.
type rowInput struct {
	// row reports whether data row i is the typed row
	row func(i int) bool
	// col is the text's column
	col int
	// ctxs has the keymap contexts in force on the row, ahead of the cell keys
	ctxs []string
	// done receives the trimmed text on the apply key
	done func(l *lister, text string) tea.Cmd
	// cancel runs on the cancel key. When it is nil, the cancel key clears the text
	cancel func(l *lister) tea.Cmd
	// text is the row's typed text, which the list reads and replaces
	text string
	// in is the text's editor, with the keys that every field shares. It is made again after the text was replaced from outside
	in *field.Field
}

// field returns the row text's editor, made from the text when there is none or the text was replaced since.
func (r *rowInput) field() *field.Field {
	if r.in == nil || r.in.Value() != r.text {
		r.in = field.New(r.text)
	}
	return r.in
}

// keep saves the row's text after an edit in its editor.
func (r *rowInput) keep() { r.text = r.field().Value() }

// cellEdit is the selected row's cell that is being typed into: its column, and its text with the caret.
type cellEdit struct {
	col int
	in  *field.Field
}

// drift is how rows read again differ from the kept rows.
type drift int

const (
	// rowsSame is the very rows kept: the spec returned the same slice to say that nothing it shows changed
	rowsSame drift = iota
	// rowsReread is rows read again with the same cells, while the spec may say something else about them besides their cells
	rowsReread
	// rowsChanged is rows with changed cells
	rowsChanged
)

// knownSpare is the number of measured texts that a set of rows keeps beyond twice its own cell count, before it clears the widths of
// removed rows.
const knownSpare = 1024

// rowSet has a table's rows as read, with every cell's width, each cell measured once. A row read again with the same cells keeps its
// widths, and the version moves only after a cell changed.
type rowSet struct {
	rows   [][]string
	widths [][]int
	ver    uint64
	// known has the widths measured so far by cell text, so a row read at another place is not measured again
	known map[string]int
	// kept has what was made from each row in a long table, keyed by the row's address in memory. A row that the spec returns as the very
	// same row, at any place, is neither measured nor lowered again, so a long list in another order, such as a search that ranks its rows
	// on every key, costs one lookup per row. It is nil when the table is short enough to make again faster than a lookup
	kept map[*string]rowKept
}

// keptFrom is the smallest row count at which a table keeps what it made from each row, keyed by the row's address in memory.
const keptFrom = 256

// listLeast is the minimum number of table lines that a list shows under its head. A view too short for them lays the list out taller than
// the view, and the window around it scrolls the list.
const listLeast = 3

// rowKept is what was made from one row: its cell count, the cell widths, and the row's lower case text after a filter read it.
type rowKept struct {
	cells   int
	widths  []int
	lower   string
	lowered bool
}

// had returns what was made before from a row that the spec returns as the very same row. It returns false when the row is another row.
// A spec never changes a returned row in place, so the very same row is unchanged.
func (s *rowSet) had(r []string) (rowKept, bool) {
	if len(r) == 0 || s.kept == nil {
		return rowKept{}, false
	}
	had, ok := s.kept[&r[0]]
	return had, ok && had.cells == len(r)
}

// take takes rows read again and reports how they differ from the kept rows. It measures the cells in every row that differs from the
// kept row at its place and was not kept at another place.
func (s *rowSet) take(rows [][]string) drift {
	if len(rows) == len(s.rows) && (len(rows) == 0 || &rows[0] == &s.rows[0]) {
		return rowsSame
	}
	if s.known == nil {
		s.known = map[string]int{}
	}
	widths := make([][]int, len(rows))
	var kept map[*string]rowKept
	if len(rows) >= keptFrom {
		kept = make(map[*string]rowKept, len(rows))
	}
	differ := len(rows) != len(s.rows)
	cells := 0
	for i, r := range rows {
		cells += len(r)
		had, held := s.had(r)
		switch {
		case i < len(s.rows) && slices.Equal(r, s.rows[i]):
			widths[i] = s.widths[i]
		case held:
			differ = true
			widths[i] = had.widths
		default:
			differ = true
			sizes := make([]int, len(r))
			for c, cell := range r {
				n, ok := s.known[cell]
				if !ok {
					n = ansi.StringWidth(cell)
					s.known[cell] = n
				}
				sizes[c] = n
			}
			widths[i] = sizes
		}
		if kept == nil || len(r) == 0 {
			continue
		}
		if !held {
			had = rowKept{cells: len(r), widths: widths[i]}
		}
		kept[&r[0]] = had
	}
	if len(s.known) > 2*cells+knownSpare {
		clear(s.known)
	}
	s.rows, s.widths, s.kept = rows, widths, kept
	if !differ {
		return rowsReread
	}
	s.ver++
	return rowsChanged
}

// lowerOf returns a row's lower case text, which the filter reads. A long table lowers each row once, however often the row moves.
func (s *rowSet) lowerOf(r []string) string {
	had, held := s.had(r)
	if held && had.lowered {
		return had.lower
	}
	text := strings.ToLower(ansi.Strip(strings.Join(r, " ")))
	if held {
		had.lower, had.lowered = text, true
		s.kept[&r[0]] = had
	}
	return text
}

// layKey is the state that the column layout depends on: the width, the rows' version, the rows that the filter shows and the columns.
type layKey struct {
	w         int
	ver, sift uint64
	cols      uint64
}

// needKey is the state that the detail row counts were measured for: the width, what the spec said and the column layout.
type needKey struct {
	w          int
	said, laid uint64
}

// needShot has the lines that one row's detail wraps to at a width, kept while the detail stays the same.
type needShot struct {
	ok    bool
	w     int
	lines []string
	n     int
}

// detailShot has the selected row's lines in the detail pane, for the pane's width, what the spec said and the column layout.
type detailShot struct {
	ok         bool
	i, w       int
	said, laid uint64
	lines      []string
}

// openShot has the lines above the rows as last wrapped, for the width, the theme and the texts.
type openShot struct {
	ok    bool
	w     int
	look  look
	rev   uint64
	lines []string
}

// gridKey is the state behind the table's grid: the column layout, the width and the theme.
type gridKey struct {
	laid uint64
	w    int
	look look
}

// rowShot is one table row's lines as last painted, kept while they paint the same way.
type rowShot struct {
	cells  []string
	mark   render.Mark
	edit   render.Edit
	edited bool
	lines  []string
}

// viewShot is the view as last drawn, kept while nothing it shows changed.
type viewShot struct {
	ok   bool
	rev  uint64
	w, h int
	look look
	view string
}

// lister is a table card with a cursor, a filter field, a detail pane, keymap actions, an editable cell, a typed row, captured keys and
// questions.
type lister struct {
	env   *Env
	title string
	glyph string
	id    string
	// ctx is the keymap context with the tab's actions. It is empty when the tab only lists
	ctx string
	// shared has the keymap contexts in force on every row besides ctx, including the typed row
	shared []string
	// primary is the action that a click on the selected row runs
	primary string
	cols    []render.Column
	rows    func() [][]string
	detail  func(i int) []string
	actions map[string]func(l *lister, i int) tea.Cmd
	// free marks the actions that apply without a row under the cursor
	free map[string]bool
	// empty returns the line that the table shows while it has no rows
	empty func() string
	// onFocus runs each time the tab gains the focus
	onFocus func(l *lister) tea.Cmd
	// hints returns the buttons for the cursor's row, which replace the context's bound actions. It is nil when the list shows the bound
	// actions
	hints func(l *lister, i int) []wm.Hint
	// typed receives text typed or pasted while the table has the keys: an unbound printable key or a paste
	typed func(l *lister, text string, pasted bool) tea.Cmd
	// input is the row that takes typing in place. It is nil when the table has no such row
	input *rowInput
	// follow keeps the cursor on the newest row while it sits there
	follow bool
	data   rowSet
	shown  []int
	sel    int
	bar    searchBar
	// expanded reports whether the detail pane was opened, and shut reports whether it was closed while columns that left the width keep
	// it open on their own
	expanded, shut bool
	pane           detailPane
	edit           *cellEdit
	onDone         func(l *lister, text string) tea.Cmd
	capture        func(l *lister, chord string) tea.Cmd
	asking         string
	ask            *question
	status         func() string
	start          int
	// lead is the row count above the table at the last paint, head is the table head's row count, and seen is the visible table row count
	lead, head, seen int
	// barred reports whether the filter field was painted at the last paint, and barY is its row.
	barred bool
	barY   int
	// sight is the number of rows that the foot left in sight at the last paint. A foot taller than its kept rows covers the list's last
	// rows, which ignore the pointer while covered.
	sight int
	// hosted reports whether the list is on a hub, which shows the list's foot in its own foot.
	hosted bool
	// intro returns the lines above the rows about the list
	intro func() []string
	// introFacts returns the labeled values laid out under the intro lines, and introFactsText has them from the last read
	introFacts     func() []render.Fact
	introFactsText []render.Fact
	// group returns the heading of data row i's group
	group func(i int) string
	// words returns the words that the filter reads for data row i besides its cells
	words func(i int) string
	// top is the first visible line of the rows and headings, and lineRows has the shown row on each visible line at the last paint, -1 on
	// a heading or a gap. A row that takes several lines has its index on each of them
	top      int
	lineRows []int
	// selY is the line among the visible lines at the last paint that the cursor row's first line is on
	selY int
	// narrowed reports whether a filter narrowed the rows at the last read, and before is the cursor's row before the filter narrowed
	// them, which the cursor returns to after the filter clears
	narrowed bool
	before   int
	// asked has the filter's words at the last read. Other words put the cursor on the first row that they leave
	asked string
	// need is the line count of the longest wrapped row detail, needFor is that measurement's state, and needs has each row's wrapped
	// detail
	need    int
	needOK  bool
	needFor needKey
	needs   []needShot
	// wraps has each wrapped detail in a long table, keyed by the detail's address in memory
	wraps map[*string]needShot
	// lay has the table's columns fitted to the text width at the last layout, and xs and widths are its column edges and widths. wrapped
	// reports whether a column narrower than its widest cell wraps cells over more lines, and talls has each data row's line count at that
	// layout, zero while not counted, for the layout generation tallsFor
	lay      render.Layout
	xs       []int
	widths   []int
	wrapped  bool
	talls    []int
	tallsFor uint64
	w, h     int
	// rest reports whether the list does not have the keys now, so its selected row is only marked
	rest bool
	// readingSince is the time that the list began to say that its rows are being read, and spun is the last drawn spinner frame beside
	// those words
	readingSince time.Time
	spun         int

	// loaded reports whether the rows were read at all. read is the change count at the last read, readAt is that read's time, and
	// sifted is the filter text at that read
	loaded bool
	read   uint64
	readAt time.Time
	sifted string
	// resift reports whether a sift is owed for a cause besides the rows and the filter text, such as columns that appeared or left
	resift bool
	// said counts the reads that returned other rows than the kept rows, which may change what the spec says besides the cells
	said uint64
	// siftOK reports whether the rows were sifted at all, and siftRev counts the changes to the rows that the filter shows
	siftOK  bool
	siftRev uint64
	// lower has every row's lower case text for the filter, for the rows' version at lowerVer
	lower    []string
	lowerVer uint64
	lowerOK  bool
	// worded has every row's lower case words from the spec for the filter besides its cells, for what the spec said and the visible
	// columns at their read
	worded     []string
	wordedSaid uint64
	wordedCols uint64
	wordedOK   bool
	// flowed has the lines under the head as built at the last sift or layout, flowW is their headings' wrapping width, zero before the
	// first layout, and flowLay is the column layout generation that their rows' line counts come from
	flowed  []flowLine
	flowW   int
	flowLay uint64
	// introText and emptyText are the spec's texts beside the rows at the last read, and textsRev is their generation
	introText []string
	emptyText string
	textsRev  uint64
	// colsRev is the revision of the spec's visible columns
	colsRev uint64
	// laid is the state of the last column layout, and layRev is that layout's generation
	laid   layKey
	laidOK bool
	layRev uint64
	// grid paints the rows and gridFor is the state it was made for. shots has the visible rows as painted with it, and headings has the
	// painted group headings
	grid     *render.Grid
	gridFor  gridKey
	shots    map[int]rowShot
	headings map[string]string
	// opened has the lines above the rows, detailed has the selected row's detail, and shot has the full view as last drawn. openW and
	// openN are the width and the row count that the opening rows first took at that width, which they keep while the list is open
	opened       openShot
	openW, openN int
	detailed     detailShot
	shot         viewShot
	// rev is the revision of what the view shows, which moves with every message the list takes and every change in its content
	rev uint64
	// railed reports whether the rows overflowed the visible area at the last paint, and railShown reports whether the inner scrollbar was
	// drawn (omitted when the view itself grew past its viewport so the outer window manager's scrollbar is the only one shown). railTop is
	// its first row, railRows is its height, railGrip is its pointer state, and side has the rows laid beside the scrollbar at the last paint.
	railed, railShown bool
	railTop, railRows int
	railGrip          Grip
	side              render.Scrolled
	turns             *wheel.Wheel
	reveal            bool
}

// rail returns the scrollbar beside the visible rows, capped with the keys that page the rows and lit where the pointer is on it.
func (l *lister) rail() Scrollbar {
	return l.railGrip.On(Scrollbar{Height: l.railRows, Total: len(l.flowed), Offset: l.top, Visible: l.railRows,
		Up: l.env.Keys.First("list.page.up"), Down: l.env.Keys.First("list.page.down")})
}

// onRail reports whether a cell lies on the scrollbar's rail beside the rows at the last paint.
func (l *lister) onRail(x, y int) bool {
	return l.railShown && l.railRows > 0 && x >= l.w-space.Rail && y >= l.railTop && y < l.railTop+l.railRows
}

// railTo scrolls the viewport to flow line top without forcibly moving selection or triggering panel loads.
func (l *lister) railTo(top int) {
	l.top = min(max(top, 0), max(len(l.flowed)-l.railRows, 0))
	l.reveal = false
}

// railClick pages the rows for a click on a scrollbar cap, and grabs the thumb for a click on the track.
func (l *lister) railClick(y int) {
	switch hit, top := l.railGrip.Press(l.rail(), y-l.railTop); hit {
	case ScrollPageUp:
		l.railTo(l.top - max(l.railRows-1, 1))
	case ScrollPageDown:
		l.railTo(l.top + max(l.railRows-1, 1))
	case ScrollJump:
		l.railTo(top)
	}
}

// Wheels reports whether a wheel turn at the cell scrolls an overflowing pane of the list: its rows or the selected row's detail.
func (l *lister) Wheels(x, y int) bool {
	rows := l.railed && l.railRows > 0 && y >= l.railTop && y < l.railTop+l.railRows
	detail := l.detailShown() && l.pane.overflows() && l.pane.covers(y)
	return y < l.sight && (rows || detail)
}

// Hover lights the part of a scrollbar under the pointer, beside the rows or beside the detail, and reports whether the lit part
// changed. A scrollbar that a press does not reach, under a question, a key capture, an open cell or a tall foot, does not light.
func (l *lister) Hover(x, y int) bool {
	if x < 0 || y < 0 || y >= l.sight || l.edit != nil || l.capture != nil || l.ask != nil {
		x, y = -1, -1
	}
	rows := l.railGrip.Hover(l.rail(), y-l.railTop, x >= 0 && l.onRail(x, y))
	pane := l.pane.hover(x, y, l.w, l.env)
	if rows || pane {
		l.rev++
		return true
	}
	return false
}

func (l *lister) Title() string    { return l.title }
func (l *lister) Glyph() string    { return l.glyph }
func (l *lister) Key() string      { return l.id }
func (l *lister) Init() tea.Cmd    { l.refresh(); return nil }
func (l *lister) Selectable() bool { return true }

// Raw reports whether the list takes every key as typed, which it does while it waits for a key to bind.
func (l *lister) Raw() bool { return l.capture != nil }

// Typing reports whether letters and numbers typed now go into the list's text (wm.Typer): while a key is being captured, while a cell is
// being edited, while the cursor is on the typed row, and while the filter field is open for typing. A pick list filters from the first
// letter typed, and while its filter is empty a number presses a numbered button. When the filter has text, numbers type into it. It
// reports false while a question is up, because y and n press the question's buttons.
func (l *lister) Typing() bool {
	switch {
	case l.capture != nil:
		return true
	case l.ask != nil:
		return false
	case l.edit != nil, l.typing():
		return true
	}
	return l.bar.Active() && (!l.bar.pinned || l.bar.Query() != "")
}

// Contexts returns the keymap contexts in force: a key capture, a question, an edit or the filter field come ahead of the table's keys.
func (l *lister) Contexts() []string {
	switch {
	case l.capture != nil:
		return []string{keys.Capture}
	case l.ask != nil:
		return []string{keys.Confirm}
	case l.edit != nil:
		return []string{keys.Edit, keys.Text}
	case l.bar.Active() && l.bar.pinned && l.ctx != "":
		// Typing in a pick list only filters it, so the row keys stay in force ahead of the filter's keys
		out := append(append([]string{l.ctx}, l.shared...), l.bar.Contexts()...)
		if l.detailShown() && l.pane.overflows() {
			out = append([]string{keys.Detail}, out...)
		}
		return out
	case l.bar.Active():
		return l.bar.Contexts()
	case l.typing():
		return append(append(slices.Clone(l.input.ctxs), l.shared...), keys.Edit, keys.Text)
	}
	out := []string{keys.Filter, keys.List, keys.Panel}
	// The paging keys scroll the detail only while it has more lines than it shows, and page the rows otherwise
	if l.detailShown() && l.pane.overflows() {
		out = append([]string{keys.Detail}, out...)
	}
	out = append(slices.Clone(l.shared), out...)
	if l.ctx != "" {
		out = append([]string{l.ctx}, out...)
	}
	return out
}

// paneOpen reports whether the detail pane is open: opened with the detail key, or open on its own while columns left the width, until
// the detail key closes it.
func (l *lister) paneOpen() bool { return l.expanded || l.lay.Gone() && !l.shut }

// detailShown reports whether the selected row's detail pane shows: it is open, and the row has a detail or cells of columns that left the
// width.
func (l *lister) detailShown() bool {
	return l.paneOpen() && (l.detail != nil || l.lay.Gone()) && l.index() >= 0
}

// typing reports whether the cursor sits on the typed row while nothing else has the keys.
func (l *lister) typing() bool {
	if l.input == nil || l.capture != nil || l.ask != nil || l.edit != nil || l.bar.Active() {
		return false
	}
	i := l.index()
	return i >= 0 && l.input.row(i)
}

// cell returns the cell being typed into: the cell opened for an edit, or the typed row once it has text. It returns nil when no cell is
// being typed into.
func (l *lister) cell() *render.Edit {
	if l.edit != nil {
		return &render.Edit{Col: l.edit.col, Text: l.edit.in.Value(), Cursor: l.edit.in.Cursor(), Selected: l.edit.in.Whole()}
	}
	if l.typing() && l.input.text != "" {
		return &render.Edit{Col: l.input.col, Text: l.input.text, Cursor: l.input.field().Cursor()}
	}
	return nil
}

// took follows an edit in the field that takes typing: the typed row saves its text, and the filter narrows the rows.
func (l *lister) took(changed bool) {
	if !changed {
		return
	}
	switch {
	case l.bar.Active():
		l.refresh()
	case l.edit == nil && l.typing():
		l.input.keep()
	}
}

// typingInto returns the field that takes typing now: the cell being edited, the filter field or the typed row. It returns nil while no
// field takes typing.
func (l *lister) typingInto() *field.Field {
	switch {
	case l.capture != nil || l.ask != nil:
		return nil
	case l.edit != nil:
		return l.edit.in
	case l.bar.Active():
		return l.bar.input()
	case l.typing():
		return l.input.field()
	}
	return nil
}

// selectRow moves the cursor to data row i and reports whether the filter shows that row.
func (l *lister) selectRow(i int) bool {
	at := slices.Index(l.shown, i)
	if at < 0 {
		return false
	}
	l.sel = at
	l.reveal = true
	l.rev++
	return true
}

// leftover passes text that no table key used to the spec's typed function.
func (l *lister) leftover(text string) tea.Cmd {
	if l.typed != nil {
		return l.typed(l, text, false)
	}
	return nil
}

// moves reports whether the message only moves the list's cursor or scrolls the list or its detail, which changes nothing that any card
// reads from a spec.
func (l *lister) moves(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case tea.MouseWheelMsg, tea.MouseMotionMsg, tea.MouseReleaseMsg:
		return true
	case tea.MouseClickMsg:
		return !l.clickRuns(msg)
	case wm.ActionMsg:
		switch msg.ID {
		case "list.down", "list.up", "list.top", "list.bottom", "list.page.down", "list.page.up", "search.next", "search.prev",
			"palette.up", "palette.down", "palette.page.up", "palette.page.down", "detail.scroll.up", "detail.scroll.down":
			return true
		case "text.line.start", "text.line.end":
			// Home and end in an empty search field go to the first and the last row
			in := l.typingInto()
			return in != nil && in == l.bar.input() && in.Empty()
		}
	}
	return false
}

// clickRuns reports whether a click on the selected row runs its action, instead of only moving the cursor or the detail.
func (l *lister) clickRuns(msg tea.MouseClickMsg) bool {
	if msg.Button != tea.MouseLeft || l.edit != nil || l.capture != nil || l.ask != nil || l.primary == "" || msg.Y >= l.sight {
		return false
	}
	if l.onBar(msg.Y) || l.detailShown() && l.pane.covers(msg.Y) || l.onRail(msg.X, msg.Y) {
		return false
	}
	at := msg.Y - l.lead - l.head
	return at >= 0 && at < len(l.lineRows) && l.lineRows[at] >= 0 && l.lineRows[at] < len(l.shown) && l.lineRows[at] == l.sel
}

// fresh reads the rows again when they may have changed since the last read, when a second passed, because cells that show elapsed time
// change with the clock, or when the filter text changed. A cell being edited keeps the rows unchanged until the edit ends.
func (l *lister) fresh() {
	if l.edit == nil && (!l.loaded || l.read != news.Load() || time.Since(l.readAt) >= time.Second || l.bar.Query() != l.sifted) {
		l.refresh()
	}
}

// refresh reads the rows again and keeps the rows with the filter text, following the newest row when asked. Rows that the spec reports
// unchanged keep their sifting, measuring and painting.
func (l *lister) refresh() {
	l.loaded, l.read, l.readAt = true, news.Load(), time.Now()
	last := l.sel >= len(l.shown)-1
	drift := rowsSame
	if l.rows != nil {
		drift = l.data.take(l.rows())
	}
	if drift != rowsSame {
		l.said++
	}
	// Cells that changed draw the list again, and so does what the spec says of rows read again while their detail shows. Rows read again
	// with the same cells and the same rows kept draw nothing again
	changed := drift == rowsChanged || drift == rowsReread && l.detailShown()
	if l.retell() {
		changed = true
	}
	query := l.bar.Query()
	terms := strings.Fields(strings.ToLower(query))
	narrowed := len(terms) > 0
	asked := strings.Join(terms, " ")
	sel := l.sel
	switch {
	case narrowed && !l.narrowed:
		l.before, l.sel, last, l.reveal = l.sel, 0, false, true
	case !narrowed && l.narrowed:
		l.sel, last, l.reveal = l.before, false, true
	case narrowed && asked != l.asked:
		l.sel, last, l.reveal = 0, false, true
	}
	l.narrowed, l.asked = narrowed, asked
	if (drift != rowsSame || query != l.sifted || l.resift || !l.siftOK) && l.sift(terms) {
		changed = true
	}
	if query != l.sifted || l.resift {
		changed = true
	}
	l.sifted, l.resift = query, false
	if l.follow && last {
		l.sel = len(l.shown) - 1
		l.reveal = true
	}
	l.sel = min(max(l.sel, 0), max(0, len(l.shown)-1))
	if changed || l.sel != sel {
		l.rev++
	}
}

// retell reads the spec's texts beside the rows and reports whether any of them changed.
func (l *lister) retell() bool {
	empty := ""
	var intro []string
	var facts []render.Fact
	if l.intro != nil {
		intro = l.intro()
	}
	if l.introFacts != nil {
		facts = l.introFacts()
	}
	if l.empty != nil {
		empty = l.empty()
	}
	if empty == l.emptyText && slices.Equal(intro, l.introText) && slices.Equal(facts, l.introFactsText) {
		return false
	}
	// The loading spinner turns from the moment the list first says that its rows are loading
	if empty == Loading && l.emptyText != Loading {
		l.readingSince, l.spun = time.Now(), 0
	}
	l.emptyText, l.introText, l.introFactsText = empty, slices.Clone(intro), slices.Clone(facts)
	l.textsRev++
	return true
}

// reading reports whether the list shows, beside a spinner, that its rows are loading.
func (l *lister) reading() bool {
	return len(l.shown) == 0 && l.empty != nil && l.emptyText == Loading && l.bar.Query() == ""
}

// Animate turns the loading spinner, and the list draws again only when the spinner's frame moved.
func (l *lister) Animate(float64) bool {
	if !l.reading() {
		return false
	}
	frame := SpinFrame(l.readingSince)
	if frame == l.spun {
		return false
	}
	l.spun = frame
	l.rev++
	return true
}

// Awake keeps the frames coming while the loading spinner turns.
func (l *lister) Awake() bool { return l.reading() }

// sift keeps the rows with every filter term, or every row without a filter, lays out the lines under the head again, and reports whether
// the kept rows or the lines changed. The rows' lower case text is made only while a filter reads it, once for each rows version.
func (l *lister) sift(terms []string) bool {
	rows := l.data.rows
	if len(terms) > 0 && (!l.lowerOK || l.lowerVer != l.data.ver || len(l.lower) != len(rows)) {
		l.lower = l.lower[:0]
		for _, r := range rows {
			l.lower = append(l.lower, l.data.lowerOf(r))
		}
		l.lowerVer, l.lowerOK = l.data.ver, true
	}
	// The spec's words for each row are read and lowered once for what the spec said and the visible columns, because a list that shows
	// only the columns that fit reads its hidden cells as words. A key typed into a search over thousands of rows reads none of them again
	stale := !l.wordedOK || l.wordedSaid != l.said || l.wordedCols != l.colsRev || len(l.worded) != len(rows)
	if len(terms) > 0 && l.words != nil && stale {
		l.worded = l.worded[:0]
		for i := range rows {
			l.worded = append(l.worded, strings.ToLower(l.words(i)))
		}
		l.wordedSaid, l.wordedCols, l.wordedOK = l.said, l.colsRev, true
	}
	shown := make([]int, 0, len(rows))
	for i := range rows {
		if len(terms) == 0 {
			shown = append(shown, i)
			continue
		}
		// A term has no spaces, so it matches in the cells or in the words, and never across both, because neither is joined to the other
		text, words := l.lower[i], ""
		if l.words != nil {
			words = l.worded[i]
		}
		held := true
		for _, term := range terms {
			if !strings.Contains(text, term) && !strings.Contains(words, term) {
				held = false
				break
			}
		}
		if held {
			shown = append(shown, i)
		}
	}
	l.siftOK = true
	moved := !slices.Equal(shown, l.shown)
	if moved {
		l.siftRev++
	}
	l.shown = shown
	flowed := l.flowOf(l.flowW, l.tall)
	moved = moved || !slices.Equal(flowed, l.flowed)
	l.flowed, l.flowLay = flowed, l.layRev
	return moved
}

// reflow lays the lines under the head out again for text tw columns wide when the last layout was for another width, because a group
// heading wraps to the text width, or for another column layout, because a row's line count follows its columns' widths.
func (l *lister) reflow(tw int) {
	if tw != l.flowW || l.flowLay != l.layRev {
		l.flowW, l.flowLay, l.flowed = tw, l.layRev, l.flowOf(tw, l.tall)
	}
}

// tall returns the number of lines that data row i takes at the last column layout: one, and more where a cell is wider than its staying
// column and wraps in it. Each row is counted once per layout.
func (l *lister) tall(i int) int {
	if !l.wrapped || i < 0 || i >= len(l.data.rows) {
		return 1
	}
	if l.tallsFor != l.layRev || len(l.talls) != len(l.data.rows) {
		l.talls, l.tallsFor = make([]int, len(l.data.rows)), l.layRev
	}
	if l.talls[i] == 0 {
		l.talls[i] = render.Height(l.data.rows[i], l.data.widths[i], l.widths)
	}
	return l.talls[i]
}

// index returns the cursor's data row, and -1 when there is no row.
func (l *lister) index() int {
	if l.sel < 0 || l.sel >= len(l.shown) {
		return -1
	}
	return l.shown[l.sel]
}

// editCell opens the selected row's cell for typing, starting from the initial text.
func (l *lister) editCell(col int, initial string, done func(l *lister, text string) tea.Cmd) {
	in := field.New(initial)
	in.SelectAll()
	l.edit, l.onDone = &cellEdit{col: col, in: in}, done
	l.rev++
}

// unfilter closes the filter field, drops its text and sifts the rows again, like a step back out of a search.
func (l *lister) unfilter() {
	l.bar.Close()
	l.rev++
	l.refresh()
}

// confirm asks a question along the bottom, and its act runs yes.
func (l *lister) confirm(q Question, yes func() tea.Cmd) {
	l.ask = &question{Question: q, yes: yes}
	l.rev++
}

// Editing reports whether a cell is being typed into.
func (l *lister) Editing() bool { return l.edit != nil }

func (l *lister) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	switch msg := msg.(type) {
	case wm.FocusMsg:
		if msg.Focused {
			l.refresh()
			if l.onFocus != nil {
				return l, l.onFocus(l)
			}
			return l, nil
		}
		l.edit, l.onDone, l.capture, l.ask = nil, nil, nil, nil
		l.bar.Accept()
	case wm.ActionMsg:
		return l, l.act(msg.ID)
	case tea.KeyPressMsg:
		switch in := l.typingInto(); {
		case l.capture != nil:
			if chord, ok := keys.Captured(msg); ok {
				done := l.capture
				l.capture = nil
				return l, done(l, chord)
			}
		case in != nil:
			l.took(in.Take(msg))
		case l.ask != nil:
		case msg.Text != "":
			return l, l.leftover(msg.Text)
		}
	case tea.PasteMsg, tea.ClipboardMsg:
		switch in := l.typingInto(); {
		case in != nil:
			l.took(in.Take(msg))
		case l.capture != nil || l.ask != nil:
		case l.typed != nil:
			if paste, ok := msg.(tea.PasteMsg); ok {
				return l, l.typed(l, paste.Content, true)
			}
		}
	case tea.MouseClickMsg:
		// The rows that a tall foot covers ignore clicks
		if msg.Button != tea.MouseLeft || l.edit != nil || l.capture != nil || l.ask != nil || msg.Y >= l.sight {
			return l, nil
		}
		if l.onBar(msg.Y) {
			l.bar.Open()
			return l, nil
		}
		if l.detailShown() && l.pane.click(msg.X, msg.Y, l.w, l.env) {
			return l, nil
		}
		l.bar.Accept()
		if l.onRail(msg.X, msg.Y) {
			l.railClick(msg.Y)
			return l, nil
		}
		at := msg.Y - l.lead - l.head
		if at < 0 || at >= len(l.lineRows) || l.lineRows[at] < 0 || l.lineRows[at] >= len(l.shown) {
			return l, nil
		}
		row := l.lineRows[at]
		if row == l.sel && l.primary != "" {
			return l, l.act(l.primary)
		}
		l.sel = row
		l.reveal = true
	case tea.MouseMotionMsg:
		pressed := msg.Button == tea.MouseLeft
		if top, held := l.railGrip.Drag(l.rail(), msg.Y-l.railTop, pressed); held {
			l.railTo(top)
			return l, nil
		}
		l.pane.drag(msg.Y, pressed, l.env)
	case tea.MouseReleaseMsg:
		l.railGrip.Release()
		l.pane.release()
	case tea.MouseWheelMsg:
		if msg.Y >= l.sight {
			return l, nil
		}
		step := wheelStep(&l.turns, msg)
		if step == 0 {
			return l, nil
		}
		if l.detailShown() && l.pane.overflows() && l.pane.wheel(msg.Y, step) {
			return l, nil
		}
		if l.railed {
			l.railTo(l.top + step)
		}
	}
	return l, nil
}

// Grabs reports whether a press at the cell grabs the scrollbar beside the rows or beside the detail. The rows that a tall foot covers grab
// nothing.
func (l *lister) Grabs(x, y int) bool {
	if l.edit != nil || l.capture != nil || l.ask != nil || y >= l.sight {
		return false
	}
	if l.onRail(x, y) && l.rail().OnTrack(y-l.railTop) {
		return true
	}
	return l.detailShown() && l.pane.grabs(x, y, l.w, l.env)
}

// act runs a keymap action on the key capture, the question, the edit, the filter field, the detail, the cursor or the tab.
func (l *lister) act(id string) tea.Cmd {
	// A list in an overlay moves with the palette keys that the overlay answers, such as a pick list's paging keys, which its own keys leave
	// unbound. A question, an edit or a key being recorded keeps those keys
	if l.ask == nil && l.edit == nil && l.capture == nil {
		switch id {
		case "palette.up":
			id = "list.up"
		case "palette.down":
			id = "list.down"
		case "palette.page.up":
			id = "list.page.up"
		case "palette.page.down":
			id = "list.page.down"
		}
	}
	switch id {
	case "capture.cancel":
		l.capture = nil
		return nil
	case "confirm.yes":
		if q := l.ask; q != nil {
			l.ask = nil
			return q.yes()
		}
		return nil
	case "confirm.no":
		l.ask = nil
		return nil
	case "edit.apply":
		if l.edit == nil {
			if l.typing() && l.input.done != nil {
				return l.input.done(l, strings.TrimSpace(l.input.text))
			}
			return nil
		}
		text := strings.TrimSpace(l.edit.in.Value())
		done := l.onDone
		l.edit, l.onDone = nil, nil
		if done != nil {
			return done(l, text)
		}
		return nil
	case "edit.cancel":
		if l.edit == nil && l.typing() {
			if l.input.cancel != nil {
				return l.input.cancel(l)
			}
			l.input.text = ""
			return nil
		}
		l.edit, l.onDone = nil, nil
		return nil
	case "search.accept":
		l.bar.Accept()
		return nil
	case "search.close":
		l.unfilter()
		return nil
	case "search.next":
		l.sel = listMove("list.down", l.sel, len(l.shown), 1)
		l.reveal = true
		return nil
	case "search.prev":
		l.sel = listMove("list.up", l.sel, len(l.shown), 1)
		l.reveal = true
		return nil
	case "filter.toggle":
		l.bar.Toggle()
		l.refresh()
		return nil
	case "list.down", "list.up", "list.top", "list.bottom", "list.page.down", "list.page.up":
		l.sel = listMove(id, l.sel, len(l.shown), l.railRows)
		l.reveal = true
		return nil
	}
	// Scrolling the detail leaves the rows unchanged, so they are not read again
	if l.pane.act(id) {
		return nil
	}
	if in := l.typingInto(); in != nil && strings.HasPrefix(id, "text.") {
		// Home and end have no caret to move in an empty search field, so they go to the first and the last row, like in a list without a
		// field
		if in == l.bar.input() && in.Empty() && (id == "text.line.start" || id == "text.line.end") {
			move := map[string]string{"text.line.start": "list.top", "text.line.end": "list.bottom"}[id]
			l.sel = listMove(move, l.sel, len(l.shown), l.railRows)
			l.reveal = true
			return nil
		}
		before := in.Value()
		cmd, _ := in.Action(id)
		l.took(in.Value() != before)
		return cmd
	}
	if fn, ok := l.actions[id]; ok && (l.free[id] || l.index() >= 0) {
		return fn(l, l.index())
	}
	return nil
}

// footing returns the rows that the list keeps along its bottom for its foot: a gap and one row of text (footRows). It returns 0 while the
// list is on a hub, because the hub keeps its own foot.
func (l *lister) footing() int {
	if l.hosted {
		return 0
	}
	return footRows
}

// footText returns the text in the list's foot: the key capture prompt or the question, whichever is up. It returns nothing while the list
// is on a hub, because the hub shows that text in its own foot.
func (l *lister) footText(w int) []string {
	if l.hosted {
		return nil
	}
	return l.prompted(w)
}

// host marks the list as on a hub, which shows the list's foot in its own foot.
func (l *lister) host() {
	if !l.hosted {
		l.hosted = true
		l.rev++
	}
}

// prompting reports whether the list asks a question or waits for a key to bind, which shows in its foot.
func (l *lister) prompting() bool { return l.capture != nil || l.ask != nil }

// prompted returns the key capture prompt or the question, whichever is up, wrapped so it reads in full and set at the text column.
func (l *lister) prompted(w int) []string {
	t := l.env.Theme
	switch {
	case l.capture != nil:
		var lines []string
		for _, part := range wrapWords(l.asking, textWidth(w)) {
			lines = append(lines, lined(render.Warm(part, t), w))
		}
		return lines
	case l.ask != nil:
		return l.ask.lines(w, t)
	}
	return nil
}

// foundCount returns the filter field's count of n rows found, with n written as number.
func foundCount(n int, number string) string { return lang.N(n, "%s found", "%s found", number) }

// field returns the filter field's row. Every list with rows shows it above its table, so nothing moves when a search starts or ends. It is
// lit while it takes typing and the list is focused, and it shows the found row count once a search narrowed the rows. The field keeps room
// for the widest possible count, a count of every row in each plural form, so the typed text never moves when the count comes, goes or
// changes length.
func (l *lister) field(w int) string {
	if len(l.data.rows) == 0 {
		return ""
	}
	total := lang.Window().Number(len(l.data.rows))
	room := 0
	for _, n := range []int{1, 2, 5, len(l.data.rows)} {
		room = max(room, ansi.StringWidth(foundCount(n, total)))
	}
	count := ""
	if l.bar.Query() != "" {
		count = foundCount(len(l.shown), lang.Window().Number(len(l.shown)))
	}
	return l.bar.View(w, count, room, !l.rest, l.env.Theme)
}

// onBar reports whether row y is the filter field's row at the last paint.
func (l *lister) onBar(y int) bool { return l.barred && y == l.barY }

// opening returns the rows above the filter field: the intro text from the last read, wrapped to the text width, then a gap and the intro
// facts laid out in two columns at that width, then a gap. It lays them out again only for another width, theme or text. The rows keep the
// count that they first took at the width while the list is open, so an intro that a spec changes anyway never moves the rows under it.
func (l *lister) opening(w int) []string {
	t := l.env.Theme
	look := lookOf(t)
	if o := &l.opened; o.ok && o.w == w && o.look == look && o.rev == l.textsRev && l.openW == w {
		return o.lines
	}
	var intro, facts []string
	for _, line := range l.introText {
		for _, part := range wrapWords(line, textWidth(w)) {
			intro = append(intro, lined(dimmed(part, t), w))
		}
	}
	for _, line := range render.Facts(l.introFactsText, textWidth(w), t) {
		facts = append(facts, lined(line, w))
	}
	// The intro text and the facts are two blocks, a gap apart
	lines := render.Blocks(intro, facts)
	if len(lines) > 0 {
		lines = append(lines, gaps()...)
	}
	l.openW, l.openN = w, heldCount(l.openW == w, l.openN, len(lines))
	lines = heldRows(lines, l.openN)
	l.opened = openShot{ok: true, w: w, look: look, rev: l.textsRev, lines: lines}
	return lines
}

// heldCount returns the row count that opening rows keep: their count now when the width changed, otherwise their largest count at the
// width, so rows under a shorter opening never move up and a longer opening shows whole.
func heldCount(same bool, had, now int) int {
	if !same {
		return now
	}
	return max(had, now)
}

// heldRows returns opening rows padded with blank rows to the n rows that the opening keeps. Rows are never cut: n is at least their count.
func heldRows(lines []string, n int) []string {
	if len(lines) >= n {
		return lines
	}
	return append(slices.Clone(lines), make([]string, n-len(lines))...)
}

// flowLine is one line under the head: a line of a shown row, or between groups a heading's line or the gap over a heading.
type flowLine struct {
	// row is the shown row on the line, and -1 on a heading or a gap
	row int
	// part is the line's place among its row's lines, zero on the row's first line and on a heading or a gap
	part int
	// heading is the heading's text on this line, and empty on a row or a gap
	heading string
}

// flowOf returns the lines under the head for text tw columns wide: every line of every shown row, tall giving a data row's line count,
// each group's heading over its first row, and a gap over each heading that follows a row. A heading in capitals wider than tw wraps over
// several lines, and before the first layout, while the width is unknown, each heading takes one line. When the table has column titles,
// the first heading gets a gap too, because the titles are a block on their own. A filter drops the headings.
func (l *lister) flowOf(tw int, tall func(i int) int) []flowLine {
	lines := make([]flowLine, 0, len(l.shown))
	grouped := l.group != nil && l.bar.Query() == ""
	titled := render.Titled(l.cols)
	last := ""
	for at, i := range l.shown {
		if grouped {
			if heading := l.group(i); heading != last {
				if heading != "" {
					for range space.Gap * min(at, 1) {
						lines = append(lines, flowLine{row: -1})
					}
					if at == 0 && titled {
						for range space.Gap {
							lines = append(lines, flowLine{row: -1})
						}
					}
					parts := []string{heading}
					if tw > 0 {
						parts = wrapWords(lang.Upper(heading), tw)
					}
					for _, part := range parts {
						lines = append(lines, flowLine{row: -1, heading: part})
					}
				}
				last = heading
			}
		}
		for part := range tall(i) {
			lines = append(lines, flowLine{row: at, part: part})
		}
	}
	return lines
}

// scroll returns the first flow line to show in body lines, revealing the cursor row only when selection moved via keyboard/filter/click.
func (l *lister) scroll(flow []flowLine, body int) int {
	if body <= 0 || len(flow) <= body {
		l.reveal = false
		return 0
	}
	last := len(flow) - body
	top := min(max(l.top, 0), last)
	if !l.reveal {
		return top
	}
	l.reveal = false
	at := slices.IndexFunc(flow, func(line flowLine) bool { return line.row == l.sel })
	if at < 0 {
		return top
	}
	end := at
	for end+1 < len(flow) && flow[end+1].row == l.sel {
		end++
	}
	if end >= top+body {
		top = end - body + 1
	}
	if at < top {
		top = at
	}
	// A heading and the gap over it come into view with the first row under them
	for lead := at; lead > 0 && flow[lead-1].row < 0 && end-(lead-1) < body; lead-- {
		top = min(top, lead-1)
	}
	return min(max(top, 0), last)
}

// layoutAt returns the spec's visible columns fitted to cells w columns wide over every shown row, from the cell widths measured when the
// rows were read, and reports whether a staying column narrower than its widest cell wraps cells over more lines.
func (l *lister) layoutAt(w int) (render.Layout, bool) {
	cells := make([][]int, len(l.shown))
	for at, i := range l.shown {
		cells[at] = l.data.widths[i]
	}
	natural := render.Widest(l.cols, cells)
	lay := render.Spread(l.cols, natural, w)
	wrapped := false
	for i, width := range lay.Widths {
		wrapped = wrapped || width > 0 && width < natural[i]
	}
	return lay, wrapped
}

// arrange lays the columns out in cells w columns wide over every shown row, so the columns stay still while the rows scroll. It lays them
// out again only when the width, the cells, the shown rows or the columns changed.
func (l *lister) arrange(w int) {
	key := layKey{w: w, ver: l.data.ver, sift: l.siftRev, cols: l.colsRev}
	if l.laidOK && l.laid == key {
		return
	}
	l.lay, l.wrapped = l.layoutAt(w)
	l.xs, l.widths = l.lay.Xs, l.lay.Widths
	l.laid, l.laidOK = key, true
	l.layRev++
}

// measure returns the rows that the column titles and the lines under them take in a pane w columns wide, after laying the columns out at
// that width.
func (l *lister) measure(w int) (head, flow int) {
	l.arrange(textWidth(w))
	l.reflow(textWidth(w))
	return len(l.painter(w, l.env.Theme, lookOf(l.env.Theme)).Titles()), len(l.flowed)
}

// painter returns the grid that paints a pane's rows at width w: the mark column and its blank before the cells, which end at the last
// text column, and every line as wide as a highlight, so the selected row's background keeps a blank after its cells and ends a rail's
// blank column away from the scrollbar. A new layout, width or theme makes a new grid, which paints every row again.
func (l *lister) painter(w int, t theme.Theme, look look) *render.Grid {
	key := gridKey{laid: l.layRev, w: w, look: look}
	if l.grid == nil || l.gridFor != key {
		l.grid, l.gridFor = render.NewGrid(l.cols, l.widths, space.Lead, lineWidth(w), t), key
		l.shots, l.headings = nil, map[string]string{}
	}
	return l.grid
}

// rowLines returns the lines of the shown row with index at. It paints the row again only when the row's cells, selection or typed text
// changed.
func (l *lister) rowLines(at int, ed *render.Edit, grid *render.Grid, next map[int]rowShot) []string {
	i := l.shown[at]
	cells := l.data.rows[i]
	shot := rowShot{cells: cells, mark: render.Plain}
	if at == l.sel {
		shot.mark = render.Lit
		if l.rest {
			shot.mark = render.Held
		} else if ed != nil {
			shot.edit, shot.edited = *ed, true
		}
	}
	if had, ok := l.shots[i]; ok && had.mark == shot.mark && had.edited == shot.edited && had.edit == shot.edit && slices.Equal(had.cells, cells) {
		next[i] = had
		return had.lines
	}
	var edit *render.Edit
	if shot.edited {
		edit = &shot.edit
	}
	shot.lines = grid.Lines(cells, shot.mark, edit)
	next[i] = shot
	return shot.lines
}

// headingLine returns a line of a group heading, wrapped to the text width, set at the text column at width w and painted once per grid.
func (l *lister) headingLine(heading string, w int, t theme.Theme) string {
	if line, ok := l.headings[heading]; ok {
		return line
	}
	line := lined(render.Group(heading, t), w)
	l.headings[heading] = line
	return line
}

// told returns row i's detail pane lines in a pane w columns wide: the left columns' cells first, laid out at the text width
// (render.LeftCells), then the spec's detail for the row a gap under them. A cell that the row's own detail already shows, such as a
// description that the detail repeats in full, does not show twice.
func (l *lister) told(i, w int) []string {
	var own []string
	if l.detail != nil {
		own = l.detail(i)
	}
	if !l.lay.Gone() || i < 0 || i >= len(l.data.rows) {
		return own
	}
	left := slices.Clone(l.lay.Left)
	cells := l.data.rows[i]
	for c := range left {
		if left[c] && c < len(cells) && shownIn(own, cells[c]) {
			left[c] = false
		}
	}
	return render.Blocks(render.LeftCells(l.cols, left, cells, textWidth(w), l.env.Theme), own)
}

// shownIn reports whether a line of the detail shows the cell's words: a line that reads as the cell, with or without a closing period, or
// a labeled value that ends with them.
func shownIn(lines []string, cell string) bool {
	words := strings.TrimSpace(ansi.Strip(cell))
	if words == "" {
		return false
	}
	for _, line := range lines {
		plain := strings.TrimSpace(ansi.Strip(line))
		if plain == words || strings.TrimSuffix(plain, ".") == strings.TrimSuffix(words, ".") || strings.HasSuffix(plain, " "+words) {
			return true
		}
	}
	return false
}

// detailOf returns row i's detail pane lines in a pane w columns wide. They are made again only after the spec may say something else, or
// after the columns were laid out again, because the left columns open the pane with their cells.
func (l *lister) detailOf(i, w int) []string {
	if d := &l.detailed; d.ok && d.i == i && d.said == l.said && d.laid == l.layRev && d.w == w {
		return d.lines
	}
	lines := l.told(i, w)
	l.detailed = detailShot{ok: true, i: i, w: w, said: l.said, laid: l.layRev, lines: lines}
	return lines
}

// View draws the list again when anything it shows changed since the last drawing, and otherwise returns the last drawing. A frame that
// only moves a spinner beside the list, or draws it again beside another pane, reads, measures and paints nothing.
func (l *lister) View(w, h int) string {
	l.fresh()
	t := l.env.Theme
	look := lookOf(t)
	if s := &l.shot; s.ok && s.rev == l.rev && s.w == w && s.h == h && s.look == look {
		return s.view
	}
	view := l.draw(w, h, t, look)
	l.shot = viewShot{ok: true, rev: l.rev, w: w, h: h, look: look, view: view}
	return view
}

// draw returns the view at the size: the opening rows, the filter field, the head, the visible rows (painted again only where they changed),
// the selected row's detail under a rule, and the foot along the bottom. Every block starts at the text column, a gap apart. The scrollbar's
// rail at the right stays clear whether or not a scrollbar shows, so nothing moves when one comes and goes. Everything above the foot is
// laid out for the rows above the rows kept for the foot: a gap and one row of text (footRows). A question or a key capture prompt that
// needs more rows than the kept ones covers the body's last rows without moving any. A view too short for the head, the first rows and the
// foot lays the list out taller than the view, and the window around the list scrolls it.
func (l *lister) draw(w, h int, t theme.Theme, look look) string {
	origH := h
	l.w, l.h = w, h
	if narrow(w) {
		l.vacate()
		return blank(h)
	}
	head := slices.Clone(l.opening(w))
	// The columns are laid out first, because the titles' rows and every row's line count follow the columns' widths
	l.arrange(textWidth(w))
	grid := l.painter(w, t, look)
	titles := grid.Titles()
	l.head = len(titles)
	l.reflow(textWidth(w))
	flow := l.flowed
	l.barred = false
	if field := l.field(w); field != "" {
		l.barred, l.barY = true, len(head)
		head = append(append(head, field), gaps()...)
	}
	l.lead = len(head)
	// The body is laid out above the rows kept for the foot. A question or a key capture prompt that needs more rows covers the body's last
	// rows without laying the body out again
	keep, said := l.footing(), l.footText(w)
	body := h - l.lead - keep
	room := func(pane int) int {
		if pane > 0 {
			return max(body-pane-ruled, l.head+2)
		}
		return body
	}
	pane := l.paneRows(w, body)
	inView := max(room(pane)-l.head, 0)
	// A view too short for the opening rows, the field, the titles and the first rows first trims the detail pane to fit inside h, and
	// only lays the list out taller than h when fewer than least rows fit even without the detail pane.
	if least := min(len(flow), listLeast); len(l.shown) > 0 && inView < least {
		if pane > 0 {
			maxPane := body - l.head - least - ruled
			if maxPane > 0 {
				pane = min(pane, maxPane)
			} else {
				pane = 0
			}
			inView = max(room(pane)-l.head, 0)
		}
		if inView < least {
			h += least - inView
			body = h - l.lead - keep
			pane = 0
			inView = max(body-l.head, 0)
		}
	}
	l.h = h
	l.railed = len(l.shown) > 0 && inView > 0 && len(flow) > inView
	l.railShown = l.railed && h == origH
	if !l.railShown {
		l.railGrip.Drop()
	}
	if len(l.shown) == 0 {
		l.pane.hide()
		l.start, l.seen, l.lineRows, l.railRows = 0, 0, nil, 0
		view, sight := footed(append(head, strings.Split(placed(w, body, l.vacancy(t)), "\n")...), said, h, keep)
		l.sight = sight
		return view
	}
	ed := l.cell()
	l.top = l.scroll(flow, inView)
	shown := flow[l.top:min(l.top+inView, len(flow))]
	l.lineRows = l.lineRows[:0]
	// A row counts as seen while any of its lines shows, and the caret's row counts from the cursor row's first line
	l.start, l.seen, l.selY = len(l.shown), 0, 0
	for y, line := range shown {
		l.lineRows = append(l.lineRows, line.row)
		if line.row < 0 {
			continue
		}
		if line.part == 0 || y == 0 {
			l.start = min(l.start, line.row)
			l.seen++
		}
		if line.row == l.sel && line.part == 0 {
			l.selY = y
		}
	}
	lines := append(head, titles...)
	// Only the visible rows are painted, and each row keeps its painting while its text stays the same
	next := make(map[int]rowShot, len(shown))
	rows := make([]string, 0, len(shown))
	for _, line := range shown {
		switch {
		case line.row >= 0:
			part := l.rowLines(line.row, ed, grid, next)
			rows = append(rows, part[min(line.part, len(part)-1)])
		case line.heading != "":
			rows = append(rows, l.headingLine(line.heading, w, t))
		default:
			rows = append(rows, "")
		}
	}
	l.shots = next
	// Rows that run past the room scroll beside a scrollbar capped with the paging keys (unless the outer window manager is scrolling)
	l.railTop, l.railRows = l.lead+l.head, inView
	if l.railShown {
		rows = l.side.Lay(l.rail(), rows, w, t)
	}
	lines = append(lines, rows...)
	// A row without a detail, or a detail without a free row, gets neither a rule nor any room
	rest := h - keep - len(lines) - ruled
	if pane > 0 && l.detailShown() && rest > 0 {
		lines = append(append(append(lines, gaps()...), render.Divider(w, t)), gaps()...)
		i := l.index()
		lines = append(lines, strings.Split(l.pane.view(l.detailOf(i, w), i, len(lines), rest, w, l.env), "\n")...)
	} else {
		l.pane.hide()
	}
	view, sight := footed(lines, said, h, keep)
	l.sight = sight
	return view
}

// vacate forgets the last paint's rows, field, scrollbar, detail and foot, for a pane too narrow to show text, so no click, wheel turn,
// grab or cursor lands on a row that is not drawn.
func (l *lister) vacate() {
	l.barred, l.railed, l.railShown = false, false, false
	l.railGrip.Drop()
	l.lineRows, l.start, l.seen, l.railRows = nil, 0, 0, 0
	l.lead, l.head, l.sight = 0, 0, 0
	l.pane.hide()
}

// vacancy returns the static text that the list shows in place of its rows while it has no rows to show: a spinner beside the loading text,
// so the list never sits still while it waits for its rows, then the text for a filter that matched nothing, the spec's empty text, or the
// kit's empty text.
func (l *lister) vacancy(t theme.Theme) string {
	switch {
	case l.reading():
		return Spinning(Loading, l.readingSince, t)
	case l.bar.Query() != "":
		return render.Dim(lang.T("Nothing matches."), t)
	case l.empty != nil:
		return render.Dim(l.emptyText, t)
	}
	return render.Dim(lang.T("No items yet."), t)
}

// Status returns the frame's trailer: the tab's status for its rows, then the counts of rows that a scrolled table hides above and below.
func (l *lister) Status() string {
	var parts []string
	if l.status != nil {
		if text := l.status(); text != "" {
			parts = append(parts, text)
		}
	}
	if above, below := l.start, len(l.shown)-l.start-l.seen; l.seen > 0 && (above > 0 || below > 0) {
		parts = append(parts, wm.HiddenText(above, max(below, 0)))
	}
	return strings.Join(parts, " "+l.env.Theme.Glyphs.Sep+" ")
}

// Cursor returns the terminal cursor: in the filter field while it takes typing, otherwise at the caret in the cell or typed row being
// typed into.
func (l *lister) Cursor() *tea.Cursor {
	if l.bar.Active() && l.barred && l.edit == nil && l.capture == nil && l.ask == nil {
		return tea.NewCursor(l.bar.CursorX(), l.barY)
	}
	ed := l.cell()
	if ed == nil || l.grid == nil || l.index() < 0 {
		return nil
	}
	// The caret sits where the grid paints it in the cursor row's lines, and a typed row that a tall foot covers hides it
	x, line := l.grid.EditSpot(*ed, l.grid.Height(l.data.rows[l.index()]))
	y := l.lead + l.head + l.selY + line
	if x < 0 || y >= l.sight || l.selY+line >= len(l.lineRows) || l.lineRows[l.selY+line] != l.sel {
		return nil
	}
	return tea.NewCursor(x, y)
}

// Hints returns the table's buttons now: the answers to a question, the way out of a key capture, and otherwise the actions for the
// cursor's row.
func (l *lister) Hints() []wm.Hint {
	if hints, up := l.prompt(); up {
		return hints
	}
	return l.buttons()
}

// prompt returns the buttons of the question, the key capture or the cell edit that has the keys ahead of the rows: the answers to the
// question, the way out of the capture, and no buttons for the edit. It reports false while the rows have the keys.
func (l *lister) prompt() ([]wm.Hint, bool) {
	switch {
	case l.capture != nil:
		return []wm.Hint{{Action: "capture.cancel"}}, true
	case l.ask != nil:
		return l.ask.hints(), true
	case l.edit != nil:
		return nil, true
	}
	return nil, false
}

// buttons returns the buttons for the cursor's row: the list's own buttons for the row, otherwise every action of the list's context that
// the list has for the row.
func (l *lister) buttons() []wm.Hint {
	if l.hints != nil {
		return l.hints(l, l.index())
	}
	if l.typing() {
		return nil
	}
	var out []wm.Hint
	for _, a := range l.env.Keys.InContexts([]string{l.ctx}) {
		if _, ok := l.actions[a.ID]; ok && a.Context == l.ctx && (l.free[a.ID] || l.index() >= 0) {
			out = append(out, wm.Hint{Action: a.ID})
		}
	}
	return out
}

// paneRows returns the rows that the detail pane keeps out of h body rows at width w: the line count of the longest wrapped row detail,
// with the left columns' cells, so the table holds still while the cursor moves, up to detailRows and half of h, and
// none while the pane is closed. The details are measured again only after the spec may say something else or the columns were laid out
// again, and an unchanged detail keeps its wrapped lines.
func (l *lister) paneRows(w, h int) int {
	if !l.detailShown() {
		return 0
	}
	if key := (needKey{w: w, said: l.said, laid: l.layRev}); !l.needOK || l.needFor != key {
		l.need, l.needFor, l.needOK = 0, key, true
		if len(l.needs) != len(l.data.rows) {
			needs := make([]needShot, len(l.data.rows))
			copy(needs, l.needs)
			l.needs = needs
		}
		// A long table keeps each wrapped detail by its address in memory, and clears them all once it keeps far more details than rows
		long := len(l.data.rows) >= keptFrom
		if !long || len(l.wraps) > 2*len(l.data.rows)+knownSpare {
			clear(l.wraps)
		}
		for i := range l.data.rows {
			lines := l.told(i, w)
			if n := l.needs[i]; !n.ok || n.w != w || !slices.Equal(n.lines, lines) {
				l.needs[i] = l.needOf(lines, w, long)
			}
			if l.need = max(l.need, l.needs[i].n); l.need >= detailRows {
				break
			}
		}
	}
	return min(l.need, detailRows, max(h/2, 1))
}

// needOf returns a detail's wrapped lines at the width. In a long table, a detail that the spec returns as the very same lines, for any
// row, is not wrapped again, so a long list in another order measures its details with one lookup per row.
func (l *lister) needOf(lines []string, w int, long bool) needShot {
	if long && len(lines) > 0 {
		if had, ok := l.wraps[&lines[0]]; ok && had.w == w && slices.Equal(had.lines, lines) {
			return had
		}
	}
	shot := needShot{ok: true, w: w, lines: slices.Clone(lines), n: len(l.pane.wrap(lines, w))}
	if long && len(lines) > 0 {
		if l.wraps == nil {
			l.wraps = map[*string]needShot{}
		}
		l.wraps[&lines[0]] = shot
	}
	return shot
}

// toggleDetail closes the detail pane when it is open, and opens it otherwise. A pane that columns that left the width opened on its own
// stays closed after this until it is opened again.
func toggleDetail(l *lister, _ int) tea.Cmd {
	open := !l.paneOpen()
	l.expanded, l.shut = open, !open
	l.rev++
	return nil
}
