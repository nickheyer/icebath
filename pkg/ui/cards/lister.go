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
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// A question asked before an act: what will happen, the act as the word on its button, and whether it deletes something for good
type Question struct {
	Text, Verb string
	Deletes    bool
}

// Question asked along the bottom of a list or a page and what the act does
type question struct {
	Question
	yes func() tea.Cmd
}

// Buttons of a question: the act on the yes key and the way out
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
		out = append(out, render.Fit(leadPad+paint(part), lineWidth(w), t))
	}
	return out
}

// Row typed into in place while the cursor sits on it, the table keys making way for the text
type rowInput struct {
	// Reports whether row i of the data is the one typed into
	row func(i int) bool
	// Cell the text shows in
	col int
	// Keymap contexts in force on the row, ahead of the cell keys
	ctxs []string
	// Handed the trimmed text on the apply key
	done func(l *lister, text string) tea.Cmd
	// Runs on the cancel key, which clears the text when nil
	cancel func(l *lister) tea.Cmd
	// Text typed into the row, what the list reads and replaces
	text string
	// Editor of the text with the keys every field shares, made again when the text was replaced from outside
	in *field.Field
}

// Field editing the row text, made from the text when there is none or the text was replaced since
func (r *rowInput) field() *field.Field {
	if r.in == nil || r.in.Value() != r.text {
		r.in = field.New(r.text)
	}
	return r.in
}

// Keeps the row text after an edit of its field
func (r *rowInput) keep() { r.text = r.field().Value() }

// Cell of the selected row being typed into, the column and the text with its caret
type cellEdit struct {
	col int
	in  *field.Field
}

// How rows read again differ from the rows held
type drift int

const (
	// The very rows held, the slice the spec returns again to say nothing it shows changed
	rowsSame drift = iota
	// Rows read again with the same cells, what the spec says of them besides their cells maybe not
	rowsReread
	// Rows whose cells changed
	rowsChanged
)

// Texts a set of rows keeps measured beyond twice its own cells, before it lets go of the texts of rows long gone
const knownSpare = 1024

// Rows of a table as read with the width of every cell, each cell measured once: a row read again with the same cells keeps the widths it
// had, and the version moves only once a cell changed
type rowSet struct {
	rows   [][]string
	widths [][]int
	ver    uint64
	// Widths measured so far by the text of the cell, so a row read at another place is not measured again
	known map[string]int
	// What was made of each row of a long table by where its cells are kept: a row the spec hands back as the very row it was, at whatever
	// place it stands now, is neither measured nor lowered again, so a long list put in another order, as a search that ranks its rows
	// does on every key, costs a lookup a row. Nil for a table short enough to make again faster than it is looked up
	kept map[*string]rowKept
}

// Fewest rows of a table that keeps what it made of each row by where its cells are kept
const keptFrom = 256

// What was made of one row: how many cells it had, their widths, and their lower case text once a filter read it
type rowKept struct {
	cells   int
	widths  []int
	lower   string
	lowered bool
}

// What was made before of a row the spec hands back as the very row it was, false for any other row. A spec never changes a row it
// returned in place, so the very row is the row as it was
func (s *rowSet) had(r []string) (rowKept, bool) {
	if len(r) == 0 || s.kept == nil {
		return rowKept{}, false
	}
	had, ok := s.kept[&r[0]]
	return had, ok && had.cells == len(r)
}

// Takes rows read again, measuring the cells of the rows that differ from those held at their place and were not held at another, and
// reports how they differ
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

// Lower case text of the cells of a row held, as a filter reads it, made once for a row of a long table however often its place changes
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

// What lays the columns out: the width, the version of the rows, the rows the filter shows and the columns
type layKey struct {
	w            int
	ver, sift    uint64
	cols, shifts uint64
}

// What the rows of the detail were measured for: the width, what the spec said and the columns as laid out
type needKey struct {
	w          int
	said, laid uint64
}

// Lines the detail of one row wraps to at a width, kept while its detail says the same
type needShot struct {
	ok    bool
	w     int
	lines []string
	n     int
}

// Detail of the row in hand as the spec said it, for what the spec said and the columns as laid out
type detailShot struct {
	ok         bool
	i          int
	said, laid uint64
	lines      []string
}

// Lines above the rows as last wrapped, for the width, the theme and the texts they came from
type openShot struct {
	ok    bool
	w     int
	look  look
	rev   uint64
	lines []string
}

// What the grid of the table was made for: the columns as laid out, the width and the theme
type gridKey struct {
	laid uint64
	w    int
	look look
}

// One row of the table as last painted, kept while it is painted the same way
type rowShot struct {
	cells  []string
	digit  string
	mark   render.Mark
	edit   render.Edit
	edited bool
	text   string
}

// The view as last drawn, kept while nothing it shows changed
type viewShot struct {
	ok   bool
	rev  uint64
	w, h int
	look look
	view string
}

// Table card with a cursor, filter bar, detail pane, keymap actions, an editable cell, a row typed into, captured keys and questions
type lister struct {
	env   *Env
	title string
	glyph string
	id    string
	// Keymap context holding the actions of the tab, empty for a tab that only lists
	ctx string
	// Keymap contexts in force on every row besides ctx, the row typed into included
	shared []string
	// Action a click on the selected row runs
	primary string
	cols    []render.Column
	rows    func() [][]string
	detail  func(i int) []string
	actions map[string]func(l *lister, i int) tea.Cmd
	// Actions that apply with no row under the cursor
	free map[string]bool
	// Line the table shows while it has no rows
	empty func() string
	// Runs each time the tab gains the focus
	onFocus func(l *lister) tea.Cmd
	// Buttons for the row under the cursor in place of every action of the context, nil for the actions as bound
	hints func(l *lister, i int) []wm.Hint
	// banner returns the line along the list's bottom while there is something to report, such as rows that failed to load.
	banner func() string
	// Takes text typed or pasted while the table holds the keys, an unbound printable key or a paste
	typed func(l *lister, text string, pasted bool) tea.Cmd
	// Runs on a digit picking one of the first ten rows in view, which show their digit
	quick func(l *lister, i int) tea.Cmd
	// Row typed into in place, nil for a table without one
	input *rowInput
	// Keeps the cursor on the newest row while it sits there
	follow   bool
	data     rowSet
	shown    []int
	sel      int
	bar      searchBar
	expanded bool
	pane     detailPane
	edit     *cellEdit
	onDone   func(l *lister, text string) tea.Cmd
	capture  func(l *lister, chord string) tea.Cmd
	asking   string
	ask      *question
	status   func() string
	start    int
	// Rows the view spends above the table, rows of its head and rows of the table in view at the last paint
	lead, head, seen int
	// barred reports whether the filter field was painted at the last paint, and barY is its row.
	barred bool
	barY   int
	// bannerW is the width at which the banner was last wrapped, and bannerMost is the highest row count that the banner reached at that
	// width. The list's bottom keeps that many rows for the banner, so nothing moves when it comes and goes.
	bannerW, bannerMost int
	// hosted reports whether the list is on a hub, which shows the list's bottom rows in its own foot.
	hosted bool
	// Lines above the rows saying what the list is
	intro func() []string
	// Heading of the group a row of the data belongs to
	group func(i int) string
	// Words the filter reads for a row of the data besides its cells
	words func(i int) string
	// First line of the rows and headings in view, and for each line in view at the last paint the shown row on it, -1 for a heading
	top      int
	lineRows []int
	// Line of the cursor row among those in view at the last paint
	selY int
	// Whether a filter narrowed the rows at the last read, and the row the cursor was on before it did, where it goes back to once the
	// filter is cleared
	narrowed bool
	before   int
	// Words of the filter at the last read: other words put the cursor on the first row they leave
	asked string
	// Lines the longest detail of a row wraps to, what it was measured for, and what each row's detail wrapped to
	need    int
	needOK  bool
	needFor needKey
	needs   []needShot
	// What each detail of a long table wrapped to by where its lines are kept
	wraps map[*string]needShot
	// Columns the view put ahead of those of the spec
	shift  int
	xs     []int
	widths []int
	w, h   int
	// Does not have the keys now, its row in hand only marked
	rest bool
	// When the list began to say that its rows are being read, and the frame of the spinner beside those words as last drawn
	readingSince time.Time
	spun         int

	// Whether the rows were read at all, the count of changes as of their last read, when that was, and the filter text they were last
	// sifted with
	loaded bool
	read   uint64
	readAt time.Time
	sifted string
	// A sift is owed for a cause besides the rows and the filter text, such as columns that came into view or left it
	resift bool
	// Generation of what the spec says besides the cells, moving at every read that is not of the very rows held
	said uint64
	// Whether the rows were sifted at all, and the generation of the rows the filter shows, moving each time they come out otherwise
	siftOK  bool
	siftRev uint64
	// Lower case text of every row the filter reads, for the version of the rows it was made from
	lower    []string
	lowerVer uint64
	lowerOK  bool
	// Lower case words the spec says of every row for the filter to read besides its cells, for what the spec said and the columns in view
	// they were asked at
	worded     []string
	wordedSaid uint64
	wordedCols uint64
	wordedOK   bool
	// Lines under the head as built at the last sift
	flowed []flowLine
	// What the spec said beside the rows at the last read, and the generation of those texts
	bannerText string
	introText  []string
	emptyText  string
	textsRev   uint64
	// Revision of the columns of the spec in view, and those columns with the column of digits ahead for a list that picks by digit
	colsRev   uint64
	quickCols []render.Column
	quickOf   uint64
	quickOK   bool
	// What the columns were last laid out for and the generation of that layout
	laid   layKey
	laidOK bool
	layRev uint64
	// Grid the rows are painted with and what it was made for, the rows in view as painted with it and the headings between them
	grid     *render.Grid
	gridFor  gridKey
	shots    map[int]rowShot
	headings map[string]string
	// Lines above the rows, the detail of the row in hand, and the whole view as last drawn
	opened   openShot
	detailed detailShot
	shot     viewShot
	// Revision of what the view shows, moving with every message the list takes and every change of what it shows
	rev uint64
	// railed reports whether a scrollbar ran beside the rows at the last paint. railTop is its first row, and railRows is its height, which
	// equals the number of table rows shown. railHeld is one past the thumb row held through a drag, and side has the rows laid beside the
	// scrollbar at the last paint.
	railed            bool
	railTop, railRows int
	railHeld          int
	side              render.Scrolled
}

// Scrollbar beside the rows in view, capped with the keys that page the rows
func (l *lister) rail() Scrollbar {
	return Scrollbar{Height: l.railRows, Total: len(l.flowed), Offset: l.top, Visible: l.railRows, Up: l.env.Keys.First("list.page.up"),
		Down: l.env.Keys.First("list.page.down")}
}

// onRail reports whether a cell lies on the scrollbar's rail beside the rows at the last paint.
func (l *lister) onRail(x, y int) bool {
	return l.railed && l.railRows > 0 && x >= l.w-space.Rail && y >= l.railTop && y < l.railTop+l.railRows
}

// Shows the rows from line top of the flow on, the cursor going to the first row from there, as a jump or drag on the scrollbar asks
func (l *lister) railTo(top int) {
	top = min(max(top, 0), max(len(l.flowed)-l.railRows, 0))
	for at := top; at < len(l.flowed); at++ {
		if row := l.flowed[at].row; row >= 0 {
			l.top, l.sel = top, row
			return
		}
	}
}

// Pages the rows for a click on a cap of the scrollbar, and takes hold of the thumb for one on its track
func (l *lister) railClick(y int) {
	g := l.rail()
	row := y - l.railTop
	switch hit, _ := g.Hit(row); hit {
	case ScrollPageUp:
		l.sel = listMove("list.page.up", l.sel, len(l.shown), l.railRows)
	case ScrollPageDown:
		l.sel = listMove("list.page.down", l.sel, len(l.shown), l.railRows)
	case ScrollJump:
		l.railHeld = g.Grab(row) + 1
		l.railTo(g.DragTo(row, l.railHeld-1))
	}
}

func (l *lister) Title() string    { return l.title }
func (l *lister) Glyph() string    { return l.glyph }
func (l *lister) Key() string      { return l.id }
func (l *lister) Init() tea.Cmd    { l.refresh(); return nil }
func (l *lister) Selectable() bool { return true }

// Takes every key as typed while it waits for a key to bind
func (l *lister) Raw() bool { return l.capture != nil }

// Keymap contexts in force, a capture, a question, an edit or the filter bar ahead of the table
func (l *lister) Contexts() []string {
	switch {
	case l.capture != nil:
		return []string{keys.Capture}
	case l.ask != nil:
		return []string{keys.Confirm}
	case l.edit != nil:
		return []string{keys.Edit, keys.Text}
	case l.bar.Active() && l.bar.pinned && l.ctx != "":
		// Typing only filters a list to pick from, so the row keys stay in force ahead of the filter's own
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

// Reports whether the detail pane of the selected row is open
func (l *lister) detailShown() bool { return l.expanded && l.detail != nil && l.index() >= 0 }

// Reports whether the cursor sits on the row typed into while nothing else holds the keys
func (l *lister) typing() bool {
	if l.input == nil || l.capture != nil || l.ask != nil || l.edit != nil || l.bar.Active() {
		return false
	}
	i := l.index()
	return i >= 0 && l.input.row(i)
}

// Cell being typed into, the one opened for an edit or the row input once it holds text, nil for none
func (l *lister) cell() *render.Edit {
	if l.edit != nil {
		return &render.Edit{Col: l.edit.col, Text: l.edit.in.Value(), Cursor: l.edit.in.Cursor(), Selected: l.edit.in.Whole()}
	}
	if l.typing() && l.input.text != "" {
		return &render.Edit{Col: l.input.col, Text: l.input.text, Cursor: l.input.field().Cursor()}
	}
	return nil
}

// Follows an edit of the field typing goes into, the row input keeping its text and the filter narrowing the rows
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

// Field typing goes into now, the cell being edited, the filter bar or the row input, nil while none takes typing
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

// Moves the cursor to row i of the data when the filter shows it
func (l *lister) selectRow(i int) bool {
	at := slices.Index(l.shown, i)
	if at < 0 {
		return false
	}
	l.sel = at
	l.rev++
	return true
}

// Takes text the table keys left over, a digit picking one of the first ten rows in view and the rest going to the spec
func (l *lister) leftover(text string) tea.Cmd {
	if l.quick != nil && len(text) == 1 && text[0] >= '0' && text[0] <= '9' {
		n := int(text[0] - '0')
		if n == 0 {
			n = 10
		}
		if row := l.start + n - 1; row < len(l.shown) && n <= l.seen {
			l.sel = row
			return l.quick(l, l.index())
		}
		return nil
	}
	if l.typed != nil {
		return l.typed(l, text, false)
	}
	return nil
}

// Whether the message only moves the cursor of the list or scrolls it or its detail, which changes nothing any card reads of the spec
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
			// Home and end in a search field that holds nothing go to the first and the last row
			in := l.typingInto()
			return in != nil && in == l.bar.input() && in.Empty()
		}
	}
	return false
}

// Whether a click runs the action of the row in hand, as a click on that row does, rather than only moving the cursor or the detail
func (l *lister) clickRuns(msg tea.MouseClickMsg) bool {
	if msg.Button != tea.MouseLeft || l.edit != nil || l.capture != nil || l.ask != nil || l.primary == "" {
		return false
	}
	if l.onBar(msg.Y) || l.detailShown() && l.pane.covers(msg.Y) || l.onRail(msg.X, msg.Y) {
		return false
	}
	at := msg.Y - l.lead - l.head
	return at >= 0 && at < len(l.lineRows) && l.lineRows[at] >= 0 && l.lineRows[at] == l.sel
}

// Reads the rows again when they may have changed since they were last read, a second went by, as cells that tell how long ago something
// was or how long it has run change with the clock alone, or the filter text changed under the list. A cell being edited keeps the rows
// as they are until the edit ends
func (l *lister) fresh() {
	if l.edit == nil && (!l.loaded || l.read != news.Load() || time.Since(l.readAt) >= time.Second || l.bar.Query() != l.sifted) {
		l.refresh()
	}
}

// Reads the rows again and keeps those holding the filter text, following the newest row when asked. Rows the spec says did not change keep
// what was sifted, measured and painted of them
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
		l.before, l.sel, last = l.sel, 0, false
	case !narrowed && l.narrowed:
		l.sel, last = l.before, false
	case narrowed && asked != l.asked:
		l.sel, last = 0, false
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
	}
	l.sel = min(max(l.sel, 0), max(0, len(l.shown)-1))
	if changed || l.sel != sel {
		l.rev++
	}
}

// Reads what the spec says beside the rows, reporting whether it says anything else than before
func (l *lister) retell() bool {
	banner, empty := "", ""
	var intro []string
	if l.banner != nil {
		banner = l.banner()
	}
	if l.intro != nil {
		intro = l.intro()
	}
	if l.empty != nil {
		empty = l.empty()
	}
	if banner == l.bannerText && empty == l.emptyText && slices.Equal(intro, l.introText) {
		return false
	}
	// The spinner beside the words that say the rows are being read turns from the moment the list first says them
	if empty == Loading && l.emptyText != Loading {
		l.readingSince, l.spun = time.Now(), 0
	}
	l.bannerText, l.emptyText, l.introText = banner, empty, slices.Clone(intro)
	l.textsRev++
	return true
}

// Whether the list says in place of its rows that they are being read, which it says beside a spinner
func (l *lister) reading() bool {
	return len(l.shown) == 0 && l.empty != nil && l.emptyText == Loading && l.bar.Query() == ""
}

// Turns the spinner beside the words that say the rows are being read, drawing the list again only when its frame moved on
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

// Keeps the frames coming while the spinner turns
func (l *lister) Awake() bool { return l.reading() }

// Keeps the rows holding every term of the filter, every row while there is none, and lays the lines under the head out again, reporting
// whether the rows kept or the lines under the head changed. The lower case text of the rows is made only while a filter reads it, once
// for each version of the rows
func (l *lister) sift(terms []string) bool {
	rows := l.data.rows
	if len(terms) > 0 && (!l.lowerOK || l.lowerVer != l.data.ver || len(l.lower) != len(rows)) {
		l.lower = l.lower[:0]
		for _, r := range rows {
			l.lower = append(l.lower, l.data.lowerOf(r))
		}
		l.lowerVer, l.lowerOK = l.data.ver, true
	}
	// The words the spec says of each row are asked for and lowered once for what the spec said and the columns in view, which the words of
	// a list that shows only the columns that fit follow, so a key typed into a search of thousands of rows asks for none of them again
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
		// A term holds no space, so it is found in the cells or in the words and never across the two: neither is joined to the other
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
	flowed := l.flowOf()
	moved = moved || !slices.Equal(flowed, l.flowed)
	l.flowed = flowed
	return moved
}

// Reports whether the table cuts the cell of a row of the data in a column of the table, because the cell is wider than the column
func (l *lister) cut(i, col int) bool {
	col += l.shift
	if i < 0 || i >= len(l.data.rows) || col-l.shift >= len(l.data.rows[i]) || col >= len(l.widths) {
		return false
	}
	return l.data.widths[i][col-l.shift] > l.widths[col]
}

// Row of the data under the cursor, -1 when there is none
func (l *lister) index() int {
	if l.sel < 0 || l.sel >= len(l.shown) {
		return -1
	}
	return l.shown[l.sel]
}

// Opens the cell of the selected row for typing, starting from its current text
func (l *lister) editCell(col int, initial string, done func(l *lister, text string) tea.Cmd) {
	in := field.New(initial)
	in.SelectAll()
	l.edit, l.onDone = &cellEdit{col: col, in: in}, done
	l.rev++
}

// Drops the filter field and its text and sifts the rows again, as a step back out of a search does
func (l *lister) unfilter() {
	l.bar.Close()
	l.rev++
	l.refresh()
}

// Asks a question along the bottom, running yes on its act
func (l *lister) confirm(q Question, yes func() tea.Cmd) {
	l.ask = &question{Question: q, yes: yes}
	l.rev++
}

// Reports whether a cell is being typed into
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
		if msg.Button != tea.MouseLeft || l.edit != nil || l.capture != nil || l.ask != nil {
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
		if at < 0 || at >= len(l.lineRows) || l.lineRows[at] < 0 {
			return l, nil
		}
		row := l.lineRows[at]
		if row == l.sel && l.primary != "" {
			return l, l.act(l.primary)
		}
		l.sel = row
	case tea.MouseMotionMsg:
		if l.railHeld > 0 {
			l.railTo(l.rail().DragTo(msg.Y-l.railTop, l.railHeld-1))
			return l, nil
		}
		l.pane.drag(msg.Y, l.env)
	case tea.MouseReleaseMsg:
		l.railHeld = 0
		l.pane.release()
	case tea.MouseWheelMsg:
		step := 1
		if msg.Button == tea.MouseWheelUp {
			step = -1
		}
		if l.detailShown() && l.pane.wheel(msg.Y, step) {
			return l, nil
		}
		l.sel = min(max(l.sel+step, 0), max(0, len(l.shown)-1))
	}
	return l, nil
}

// Reports whether a press at the cell takes hold of the scrollbar of the rows or of the detail pane
func (l *lister) Grabs(x, y int) bool {
	if l.edit != nil || l.capture != nil || l.ask != nil {
		return false
	}
	if l.onRail(x, y) && l.rail().OnTrack(y-l.railTop) {
		return true
	}
	return l.detailShown() && l.pane.grabs(x, y, l.w, l.env)
}

// Carries out a keymap action on the capture, question, edit, filter bar, detail, cursor or tab
func (l *lister) act(id string) tea.Cmd {
	// A list floating in an overlay moves with the palette keys the overlay answers, those its own keys leave unbound such as the paging
	// keys of a list to pick from, unless a question, an edit or a key being recorded holds the keys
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
		return nil
	case "search.prev":
		l.sel = listMove("list.up", l.sel, len(l.shown), 1)
		return nil
	case "filter.toggle":
		l.bar.Toggle()
		l.refresh()
		return nil
	case "list.down", "list.up", "list.top", "list.bottom", "list.page.down", "list.page.up":
		l.sel = listMove(id, l.sel, len(l.shown), l.railRows)
		return nil
	}
	// Scrolling the detail moves nothing of the rows, so they are not read again for it
	if l.pane.act(id) {
		return nil
	}
	if in := l.typingInto(); in != nil && strings.HasPrefix(id, "text.") {
		// Home and end have no caret to move in a search field that holds nothing: they go to the first and the last row, as they do in
		// a list with no field
		if in == l.bar.input() && in.Empty() && (id == "text.line.start" || id == "text.line.end") {
			move := map[string]string{"text.line.start": "list.top", "text.line.end": "list.bottom"}[id]
			l.sel = listMove(move, l.sel, len(l.shown), l.railRows)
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

// foot returns the rows along the list's bottom: a gap, then the key capture prompt, the question or the banner, whichever comes first. It
// returns nothing while the list is on a hub, because the hub shows these rows in its own foot.
func (l *lister) foot(w int) []string {
	if l.hosted {
		return nil
	}
	said := l.prompted(w)
	banner, keep := l.bannered(w)
	if said == nil {
		said = banner
	}
	rows := max(len(said), keep)
	if rows == 0 {
		return nil
	}
	foot := append(gaps(), said...)
	for len(foot) < space.Gap+rows {
		foot = append(foot, "")
	}
	return foot
}

// host marks the list as on a hub, which shows the list's bottom rows in its own foot.
func (l *lister) host() {
	if !l.hosted {
		l.hosted = true
		l.rev++
	}
}

// prompted returns the key capture prompt or the question, whichever is up, wrapped so it reads in full and set at the text column.
func (l *lister) prompted(w int) []string {
	t := l.env.Theme
	switch {
	case l.capture != nil:
		var lines []string
		for _, part := range wrapWords(l.asking, textWidth(w)) {
			lines = append(lines, render.Fit(leadPad+render.Warm(part, t), lineWidth(w), t))
		}
		return lines
	case l.ask != nil:
		return l.ask.lines(w, t)
	}
	return nil
}

// bannered returns the banner from the last read, wrapped to the text width and set at the text column, and the row count kept for it: the
// highest count that the banner reached at this width, so nothing above moves when the banner comes and goes. A list without a banner
// keeps zero rows.
func (l *lister) bannered(w int) ([]string, int) {
	if l.banner == nil {
		return nil, 0
	}
	t := l.env.Theme
	var lines []string
	if l.bannerText != "" {
		for _, part := range wrapWords(l.bannerText, textWidth(w)) {
			lines = append(lines, render.Fit(leadPad+render.Warm(part, t), lineWidth(w), t))
		}
	}
	if w != l.bannerW {
		l.bannerW, l.bannerMost = w, 0
	}
	l.bannerMost = max(l.bannerMost, len(lines), 1)
	return lines, l.bannerMost
}

// field returns the filter field's row. Every list with rows shows it above its table, so nothing moves when a search starts or ends. It is
// lit while it takes typing and the list is focused, and it shows the found row count once a search narrowed the rows.
func (l *lister) field(w int) string {
	if len(l.data.rows) == 0 {
		return ""
	}
	count := ""
	if l.bar.Query() != "" {
		count = lang.N(len(l.shown), "%s found", "%s found", lang.Window().Number(len(l.shown)))
	}
	return l.bar.View(w, count, !l.rest, l.env.Theme)
}

// onBar reports whether row y is the filter field's row at the last paint.
func (l *lister) onBar(y int) bool { return l.barred && y == l.barY }

// opening returns the rows above the filter field: the intro text from the last read, wrapped to the text width, then a gap. It wraps again
// only for another width, theme or text.
func (l *lister) opening(w int) []string {
	t := l.env.Theme
	look := lookOf(t)
	if o := &l.opened; o.ok && o.w == w && o.look == look && o.rev == l.textsRev {
		return o.lines
	}
	var lines []string
	for _, line := range l.introText {
		for _, part := range wrapWords(line, textWidth(w)) {
			lines = append(lines, render.Fit(leadPad+render.Dim(part, t), lineWidth(w), t))
		}
	}
	if len(lines) > 0 {
		lines = append(lines, gaps()...)
	}
	l.opened = openShot{ok: true, w: w, look: look, rev: l.textsRev, lines: lines}
	return lines
}

// One line under the head: a shown row, or between groups a heading or the gap over one
type flowLine struct {
	// Shown row on the line, -1 for a heading or a gap
	row int
	// Words of a heading, empty on a row and on a gap
	heading string
}

// Lines under the head as built at the last sift
func (l *lister) flow() []flowLine { return l.flowed }

// flowOf returns the lines under the head: every shown row, each group's heading over its first row, and a gap over each heading but the
// first. A filter drops the headings.
func (l *lister) flowOf() []flowLine {
	lines := make([]flowLine, 0, len(l.shown))
	grouped := l.group != nil && l.bar.Query() == ""
	last := ""
	for at, i := range l.shown {
		if grouped {
			if heading := l.group(i); heading != last {
				if heading != "" {
					for range space.Gap * min(at, 1) {
						lines = append(lines, flowLine{row: -1})
					}
					lines = append(lines, flowLine{row: -1, heading: heading})
				}
				last = heading
			}
		}
		lines = append(lines, flowLine{row: at})
	}
	return lines
}

// First line of the flow to show in body lines so the cursor row is in view, with the heading over it when it leads its group
func (l *lister) scroll(flow []flowLine, body int) int {
	at := slices.IndexFunc(flow, func(line flowLine) bool { return line.row == l.sel })
	if at < 0 || body <= 0 || len(flow) <= body {
		return 0
	}
	top := min(l.top, len(flow)-body)
	if at < top {
		top = at
	}
	if at >= top+body {
		top = at - body + 1
	}
	// A heading and the gap over it come into view with the first row under them
	for lead := at; lead > 0 && flow[lead-1].row < 0 && at-(lead-1) < body; lead-- {
		top = min(top, lead-1)
	}
	return max(top, 0)
}

// Columns of the table: those of the spec in view, with the column of digits ahead for a list that picks by digit
func (l *lister) table() []render.Column {
	if l.quick == nil {
		return l.cols
	}
	if !l.quickOK || l.quickOf != l.colsRev {
		l.quickCols = append([]render.Column{{Title: "#", Right: true}}, l.cols...)
		l.quickOf, l.quickOK = l.colsRev, true
	}
	return l.quickCols
}

// arrange lays the columns out in cells w columns wide over every shown row, from the cell widths measured when the rows were read, so the
// columns stay still while the rows scroll. It lays them out again only when the width, the cells, the shown rows or the columns changed.
func (l *lister) arrange(cols []render.Column, w int) {
	key := layKey{w: w, ver: l.data.ver, sift: l.siftRev, cols: l.colsRev, shifts: uint64(l.shift)}
	if l.laidOK && l.laid == key {
		return
	}
	cells := make([][]int, len(l.shown))
	for at, i := range l.shown {
		cells[at] = l.data.widths[i]
	}
	natural := render.Widest(cols[l.shift:], cells)
	if l.shift > 0 {
		// Every shown row has a digit or room for one
		digits := ansi.StringWidth(cols[0].Title)
		if len(l.shown) > 0 {
			digits = max(digits, 1)
		}
		natural = append([]int{digits}, natural...)
	}
	l.xs, l.widths = render.Spread(cols, natural, w)
	l.laid, l.laidOK = key, true
	l.layRev++
}

// painter returns the grid that paints a pane's rows at width w: the mark column and its blank before the cells, and every line ending at
// the last text column. A new layout, width or theme makes a new grid, which paints every row again.
func (l *lister) painter(cols []render.Column, w int, t theme.Theme, look look) *render.Grid {
	key := gridKey{laid: l.layRev, w: w, look: look}
	if l.grid == nil || l.gridFor != key {
		l.grid, l.gridFor = render.NewGrid(cols, l.widths, space.Lead, lineWidth(w), t), key
		l.shots, l.headings = nil, map[string]string{}
	}
	return l.grid
}

// Line of shown row at, painted again only when its cells, its digit, whether it is in hand or what is typed into it changed
func (l *lister) rowLine(at int, ed *render.Edit, grid *render.Grid, next map[int]rowShot) string {
	i := l.shown[at]
	cells := l.data.rows[i]
	shot := rowShot{cells: cells, mark: render.Plain}
	if l.quick != nil {
		if n := at - l.start + 1; n >= 1 && n <= 10 {
			shot.digit = string(rune('0' + n%10))
		}
	}
	if at == l.sel {
		shot.mark = render.Lit
		if l.rest {
			shot.mark = render.Held
		} else if ed != nil {
			shot.edit, shot.edited = *ed, true
		}
	}
	if had, ok := l.shots[i]; ok && had.digit == shot.digit && had.mark == shot.mark && had.edited == shot.edited && had.edit == shot.edit &&
		slices.Equal(had.cells, cells) {
		next[i] = had
		return had.text
	}
	painted := cells
	if l.quick != nil {
		painted = append([]string{shot.digit}, cells...)
	}
	var edit *render.Edit
	if shot.edited {
		edit = &shot.edit
	}
	shot.text = grid.Row(painted, shot.mark, edit)
	next[i] = shot
	return shot.text
}

// headingLine returns a group heading's line, set at the text column at width w and painted once per grid.
func (l *lister) headingLine(heading string, w int, t theme.Theme) string {
	if line, ok := l.headings[heading]; ok {
		return line
	}
	line := render.Fit(leadPad+render.Group(heading, t), lineWidth(w), t)
	l.headings[heading] = line
	return line
}

// Detail of row i as the spec said it, asked again only once the spec may say something else or the columns, which it may name as cut,
// were laid out again
func (l *lister) detailOf(i int) []string {
	if d := &l.detailed; d.ok && d.i == i && d.said == l.said && d.laid == l.layRev {
		return d.lines
	}
	lines := l.detail(i)
	l.detailed = detailShot{ok: true, i: i, said: l.said, laid: l.layRev, lines: lines}
	return lines
}

// Draws the list again when anything it shows changed since it was last drawn, and else hands back the view as drawn: a frame that only
// moves a spinner beside it or draws it again beside another pane reads, measures and paints nothing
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
// the selected row's detail under a rule, and the rows along the bottom. Every block starts at the text column, a gap apart. The scrollbar's
// rail at the right stays clear whether or not a scrollbar shows, so nothing moves when one comes and goes.
func (l *lister) draw(w, h int, t theme.Theme, look look) string {
	l.w, l.h = w, h
	head := slices.Clone(l.opening(w))
	l.shift = 0
	if l.quick != nil {
		l.shift = 1
	}
	cols := l.table()
	l.head = render.Head(cols)
	flow := l.flowed
	l.barred = false
	if field := l.field(w); field != "" {
		l.barred, l.barY = true, len(head)
		head = append(append(head, field), gaps()...)
	}
	l.lead = len(head)
	foot := l.foot(w)
	body := h - l.lead - len(foot)
	room := func(pane int) int {
		if pane > 0 {
			return max(body-pane-ruled, l.head+2)
		}
		return body
	}
	// Column widths are known before a row's detail is read, because the detail may say what its row had to cut
	l.arrange(cols, textWidth(w))
	pane := l.paneRows(w, h-l.lead)
	inView := max(room(pane)-l.head, 0)
	l.railed = len(l.shown) > 0 && inView > 0 && len(flow) > inView
	if !l.railed {
		l.railHeld = 0
	}
	if len(l.shown) == 0 {
		l.pane.hide()
		l.start, l.seen, l.lineRows, l.railRows = 0, 0, nil, 0
		empty := lang.T("Nothing here yet.")
		switch {
		case l.reading():
			// Rows being read are waited for beside a spinner, so the list never sits still while it has nothing to show yet
			return footed(append(head, strings.Split(placed(w, body, Spinning(Loading, l.readingSince, t)), "\n")...), foot, h)
		case l.bar.Query() != "":
			empty = lang.T("Nothing matches “%s”.", l.bar.Query())
		case l.empty != nil:
			empty = l.emptyText
		}
		return footed(append(head, strings.Split(emptyView(w, body, empty, t), "\n")...), foot, h)
	}
	ed := l.cell()
	l.top = l.scroll(flow, inView)
	shown := flow[l.top:min(l.top+inView, len(flow))]
	l.lineRows = l.lineRows[:0]
	l.start, l.seen, l.selY = len(l.shown), 0, 0
	for y, line := range shown {
		l.lineRows = append(l.lineRows, line.row)
		if line.row < 0 {
			continue
		}
		l.start = min(l.start, line.row)
		l.seen++
		if line.row == l.sel {
			l.selY = y
		}
	}
	if l.quick != nil && ed != nil {
		ed = &render.Edit{Col: ed.Col + 1, Text: ed.Text, Cursor: ed.Cursor, Selected: ed.Selected}
	}
	grid := l.painter(cols, w, t, look)
	lines := append(head, grid.Titles()...)
	// Only the rows in view are painted, each kept as painted while it reads the same
	next := make(map[int]rowShot, len(shown))
	rows := make([]string, 0, len(shown))
	for _, line := range shown {
		switch {
		case line.row >= 0:
			rows = append(rows, l.rowLine(line.row, ed, grid, next))
		case line.heading != "":
			rows = append(rows, l.headingLine(line.heading, w, t))
		default:
			rows = append(rows, "")
		}
	}
	l.shots = next
	// Rows that run past the room scroll beside a scrollbar capped with the paging keys
	l.railTop, l.railRows = l.lead+l.head, inView
	if l.railed {
		rows = l.side.Lay(l.rail(), rows, w, t)
	}
	lines = append(lines, rows...)
	// A row without a detail, or a detail without a free row, gets neither a rule nor any room
	rest := h - len(lines) - len(foot) - ruled
	if pane == 0 || !l.detailShown() || rest <= 0 {
		l.pane.hide()
		return footed(lines, foot, h)
	}
	lines = append(append(append(lines, gaps()...), render.Divider(w, t)), gaps()...)
	i := l.index()
	lines = append(lines, strings.Split(l.pane.view(l.detailOf(i), i, len(lines), rest, w, l.env), "\n")...)
	return footed(lines, foot, h)
}

// Trailer on the frame, what the tab says about its rows and then how many of them a scrolled table hides above and below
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

// Cursor in the filter bar while it takes typing, otherwise at the end of the cell being typed into, the start of the row input while it is
// empty
func (l *lister) Cursor() *tea.Cursor {
	if l.bar.Active() && l.barred && l.edit == nil && l.capture == nil && l.ask == nil {
		return tea.NewCursor(l.bar.CursorX(), l.barY)
	}
	col, n := -1, 0
	switch {
	case l.edit != nil:
		col, n = l.edit.col, ansi.StringWidth(string([]rune(l.edit.in.Value())[:l.edit.in.Cursor()]))
	case l.typing():
		col, n = l.input.col, ansi.StringWidth(string([]rune(l.input.text)[:l.input.field().Cursor()]))
	}
	if col < 0 {
		return nil
	}
	col += l.shift
	if col >= len(l.xs) || l.widths[col] == 0 {
		return nil
	}
	y := l.lead + l.head + l.selY
	x := space.Lead + l.xs[col] + min(n, max(l.widths[col]-1, 0))
	return tea.NewCursor(x, y)
}

// Buttons of the table now: the answers to a question, the way out of a key capture, otherwise what can be done with the row under the
// cursor
func (l *lister) Hints() []wm.Hint {
	switch {
	case l.capture != nil:
		return []wm.Hint{{Action: "capture.cancel"}}
	case l.ask != nil:
		return l.ask.hints()
	case l.edit != nil:
		return nil
	}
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

// Rows the detail pane keeps out of h at width w: as many as the longest detail of a row wraps to, so the table holds still while the
// cursor moves, up to detailRows and half of h, none while the pane is closed. The details are measured again only once the spec may say
// something else or the columns were laid out again, and a detail that says what it said before keeps what it wrapped to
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
		// A long table keeps what each detail wrapped to by where its lines are kept, and lets go of all of it once that holds far more
		// than the rows there are
		long := len(l.data.rows) >= keptFrom
		if !long || len(l.wraps) > 2*len(l.data.rows)+knownSpare {
			clear(l.wraps)
		}
		for i := range l.data.rows {
			lines := l.detail(i)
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

// Lines a detail wraps to at the width. In a long table a detail the spec hands back as the very lines it said before, for whatever row
// it says them now, is not wrapped again, so a long list put in another order measures its details with a lookup a row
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

func toggleDetail(l *lister, i int) tea.Cmd {
	l.expanded = !l.expanded
	l.rev++
	return nil
}
