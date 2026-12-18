package cards

import (
	"cmp"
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

// Question defines an inline confirmation prompt with button label and destructive flag.
type Question struct {
	Text, Verb string
	Deletes    bool
}

// question pairs a Question with its confirmation callback.
type question struct {
	Question
	yes func() tea.Cmd
}

// hints returns the confirmation and cancel action hints.
func (q *question) hints() []wm.Hint {
	return []wm.Hint{{Action: "confirm.yes", Label: q.Verb}, {Action: "confirm.no", Label: lang.T("cancel")}}
}

// lines wraps the question text to width w, colored as alarm text when destructive.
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

// rowInput configures an inline editable table row.
type rowInput struct {
	// row reports whether data row i is the editable row.
	row func(i int) bool
	// col is the editable cell column index.
	col int
	// ctxs lists keymap contexts active ahead of cell editing keys.
	ctxs []string
	// done receives the trimmed text on submit.
	done func(l *lister, text string) tea.Cmd
	// cancel runs on cancel; when nil, canceling clears the text.
	cancel func(l *lister) tea.Cmd
	// text stores the current row input text.
	text string
	// in is the line editor, recreated when text changes externally.
	in *field.Field
}

// field lazily creates or updates the row editor to match r.text.
func (r *rowInput) field() *field.Field {
	if r.in == nil || r.in.Value() != r.text {
		r.in = field.New(r.text)
	}
	return r.in
}

// keep saves the editor value back to r.text.
func (r *rowInput) keep() { r.text = r.field().Value() }

// cellEdit tracks the active cell editor column and field.
type cellEdit struct {
	col int
	in  *field.Field
}

// drift classifies changes between refreshed table rows.
type drift int

const (
	// Exact same slice reference; content unchanged.
	rowsSame drift = iota
	// New slice with identical cell contents.
	rowsReread
	// Cell contents or row count changed.
	rowsChanged
)

// knownSpare caps cached cell width entries beyond twice the active cell count.
const knownSpare = 1024

// rowSet caches table rows and measured cell widths across refreshes.
type rowSet struct {
	rows   [][]string
	widths [][]int
	ver    uint64
	// known caches measured widths by cell text across row reorders.
	known map[string]int
	// kept caches per-row widths and lowercase text by row pointer for large tables.
	kept map[*string]rowKept
}

// keptFrom is the minimum row count at which pointer-keyed row caching activates.
const keptFrom = 256

// listLeast is the minimum number of visible table rows before outer scrolling engages.
const listLeast = 3

// rowKept caches cell count, measured widths, and lowercase filter text for a row.
type rowKept struct {
	cells   int
	widths  []int
	lower   string
	lowered bool
}

// had returns cached row metrics if row r is an unchanged row slice from a prior render.
func (s *rowSet) had(r []string) (rowKept, bool) {
	if len(r) == 0 || s.kept == nil {
		return rowKept{}, false
	}
	had, ok := s.kept[&r[0]]
	return had, ok && had.cells == len(r)
}

// take updates cached rows and widths, returning how the rows changed.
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

// lowerOf returns the cached lowercase searchable text for row r.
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

// layKey captures inputs affecting column layout.
type layKey struct {
	w         int
	ver, sift uint64
	cols      uint64
}

// needKey captures inputs affecting detail pane height measurement.
type needKey struct {
	w          int
	said, laid uint64
}

// needShot caches a single row's wrapped detail lines and height.
type needShot struct {
	ok    bool
	w     int
	lines []string
	n     int
}

// detailShot caches the selected row's rendered detail lines.
type detailShot struct {
	ok         bool
	i, w       int
	said, laid uint64
	lines      []string
}

// openShot caches wrapped header lines above the filter bar.
type openShot struct {
	ok    bool
	w     int
	look  look
	rev   uint64
	lines []string
}

// gridKey captures inputs affecting row grid rendering.
type gridKey struct {
	laid uint64
	w    int
	look look
}

// rowShot caches rendered lines for a single table row.
type rowShot struct {
	cells  []string
	mark   render.Mark
	edit   render.Edit
	edited bool
	lines  []string
}

// viewShot caches the complete rendered view output.
type viewShot struct {
	ok   bool
	rev  uint64
	w, h int
	look look
	view string
}

// lister implements a filterable table with detail pane, inline editing, key capture, and confirmations.
type lister struct {
	env *Env
	// ranked filters by fuzzy subsequence and orders matches best first, for pick lists; tables keep substring filtering in order.
	ranked       bool
	unranked     bool
	remoteSearch bool
	title        string
	glyph        string
	id           string
	// ctx is the primary keymap context; empty for read-only lists.
	ctx string
	// shared lists keymap contexts active on every row, including typed rows.
	shared []string
	// primary is the action invoked on clicking the selected row.
	primary string
	cols    []render.Column
	rows    func() [][]string
	detail  func(i int) []string
	actions map[string]func(l *lister, i int) tea.Cmd
	// free marks actions valid without a selected row.
	free map[string]bool
	// empty returns placeholder text when the table is empty.
	empty func() string
	// onFocus runs each time the tab gains focus.
	onFocus func(l *lister) tea.Cmd
	// hints overrides context-derived buttons for the selected row; nil uses bound actions.
	hints func(l *lister, i int) []wm.Hint
	// typed handles unbound printable keystrokes and pastes.
	typed func(l *lister, text string, pasted bool) tea.Cmd
	// input configures the inline editable row, or nil if absent.
	input *rowInput
	// follow keeps the cursor on the newest row while positioned there.
	follow bool
	data   rowSet
	shown  []int
	sel    int
	bar    searchBar
	// expanded tracks explicit detail toggle; shut suppresses auto-opening when columns overflow.
	expanded, shut bool
	pane           detailPane
	edit           *cellEdit
	onDone         func(l *lister, text string) tea.Cmd
	capture        func(l *lister, chord string) tea.Cmd
	asking         string
	ask            *question
	status         func() string
	start          int
	// lead, head, and seen track header row count, column title rows, and visible row count.
	lead, head, seen int
	// barred reports whether the filter bar was rendered; barY is its row index.
	barred bool
	barY   int
	// sight tracks visible rows above any tall confirmation prompt overlaying the bottom.
	sight int
	// hosted reports whether a hosting Hub renders the footer.
	hosted bool
	// intro returns static header lines above the table.
	intro func() []string
	// introFacts returns static key-value metadata below intro; introFactsText caches the last read.
	introFacts     func() []render.Fact
	introFactsText []render.Fact
	// group returns the group heading for data row i.
	group func(i int) string
	// words returns extra searchable text for data row i.
	words func(i int) string
	// top is the first visible flow line; lineRows maps visible rows to shown indices (-1 for headers/gaps).
	top      int
	lineRows []int
	// selY is the relative row offset of the selected row's first line.
	selY int
	// narrowed tracks active filtering; before saves pre-filter selection for restore on clear.
	narrowed bool
	before   int
	// asked caches the active filter terms to reset selection when the query changes.
	asked string
	// need, needOK, needFor, and needs cache the maximum detail height across rows.
	need    int
	needOK  bool
	needFor needKey
	needs   []needShot
	// wraps caches wrapped detail lines by slice pointer for large tables.
	wraps map[*string]needShot
	// lay, xs, widths, wrapped, talls, and tallsFor cache column layout and per-row line heights.
	lay      render.Layout
	xs       []int
	widths   []int
	wrapped  bool
	talls    []int
	tallsFor uint64
	w, h     int
	// rest dims the selection highlight into a passive marker when unfocused.
	rest bool
	// readingSince and spun track the loading spinner animation state.
	readingSince time.Time
	spun         int

	// loaded, read, readAt, and sifted track row fetch freshness.
	loaded bool
	read   uint64
	readAt time.Time
	sifted string
	// resift marks whether rows need re-filtering due to column changes.
	resift bool
	// said increments when Rows returns a different slice.
	said uint64
	// siftOK and siftRev track filtered result state.
	siftOK  bool
	siftRev uint64
	// lower caches lowercase row cell text for lowerVer.
	lower    []string
	lowerVer uint64
	lowerOK  bool
	// worded caches lowercase extra words for wordedSaid and wordedCols.
	worded     []string
	wordedSaid uint64
	wordedCols uint64
	wordedOK   bool
	// flowed, flowW, and flowLay cache laid-out flow lines under the table header.
	flowed  []flowLine
	flowW   int
	flowLay uint64
	// introText, emptyText, and textsRev cache static intro and empty-state strings.
	introText []string
	emptyText string
	textsRev  uint64
	// colsRev tracks column definition changes.
	colsRev uint64
	// laid, laidOK, and layRev cache column layout state.
	laid   layKey
	laidOK bool
	layRev uint64
	// grid, gridFor, shots, and headings cache rendered rows and group headings.
	grid     *render.Grid
	gridFor  gridKey
	shots    map[int]rowShot
	headings map[string]string
	// opened, openW, openN, detailed, and shot cache rendered intro, detail, and full view.
	opened       openShot
	openW, openN int
	detailed     detailShot
	shot         viewShot
	// rev increments on any visible state or input change.
	rev uint64
	// railed, railShown, railTop, railRows, railGrip, and side track row scrollbar state.
	railed, railShown bool
	railTop, railRows int
	railGrip          Grip
	side              render.Scrolled
	turns             *wheel.Wheel
	reveal            bool
}

// rail builds the Scrollbar state for visible rows with paging shortcuts.
func (l *lister) rail() Scrollbar {
	return l.railGrip.On(Scrollbar{Height: l.railRows, Total: len(l.flowed), Offset: l.top, Visible: l.railRows,
		Up: l.env.Keys.First("list.page.up"), Down: l.env.Keys.First("list.page.down")})
}

// onRail reports whether (x, y) is on the row scrollbar rail.
func (l *lister) onRail(x, y int) bool {
	return l.railShown && l.railRows > 0 && x >= l.w-space.Rail && y >= l.railTop && y < l.railTop+l.railRows
}

// railTo scrolls to flow line top without changing selection.
func (l *lister) railTo(top int) {
	l.top = min(max(top, 0), max(len(l.flowed)-l.railRows, 0))
	l.reveal = false
}

// railClick handles clicks on row scrollbar caps or track.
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

// Wheels reports whether wheel scrolling at (x, y) scrolls rows or the detail pane.
func (l *lister) Wheels(x, y int) bool {
	rows := l.railed && l.railRows > 0 && y >= l.railTop && y < l.railTop+l.railRows
	detail := l.detailShown() && l.pane.overflows() && l.pane.covers(y)
	return y < l.sight && (rows || detail)
}

// Hover updates scrollbar hover state for rows and detail, ignoring covered or modal rows.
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

// Sweeps returns the text of row y: short of the scrollbar rail on the rows the list or its detail pane scrolls, and whole elsewhere.
func (l *lister) Sweeps(y int, spans []wm.Span) []wm.Span {
	if l.railShown && y >= l.railTop && y < l.railTop+l.railRows || l.pane.railed(y) {
		return append(spans, wm.Span{From: 0, To: lineWidth(l.w)})
	}
	return append(spans, allText)
}

// Raw reports whether key capture mode requires all raw keystrokes.
func (l *lister) Raw() bool { return l.capture != nil }

// Typing reports whether keystrokes go to key capture, cell editing, row input, or an active filter bar.
func (l *lister) Typing() bool {
	switch {
	case l.capture != nil:
		return true
	case l.ask != nil:
		return false
	case l.edit != nil, l.typing():
		return true
	}
	return l.bar.Active()
}

// Contexts returns active keymap contexts ordered by priority.
func (l *lister) Contexts() []string {
	switch {
	case l.capture != nil:
		return []string{keys.Capture}
	case l.ask != nil:
		return []string{keys.Confirm}
	case l.edit != nil:
		return []string{keys.Edit, keys.Text}
	case l.bar.Active() && l.bar.pinned && l.ctx != "":
		// In pick lists, row keys stay prioritized over filter editing keys.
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
	// Enable detail paging keys only when the detail pane overflows.
	if l.detailShown() && l.pane.overflows() {
		out = append([]string{keys.Detail}, out...)
	}
	out = append(slices.Clone(l.shared), out...)
	if l.ctx != "" {
		out = append([]string{l.ctx}, out...)
	}
	return out
}

// paneOpen reports whether the detail pane is open manually or automatically due to hidden columns.
func (l *lister) paneOpen() bool { return l.expanded || l.lay.Gone() && !l.shut }

// detailShown reports whether the selected row has detail content to display.
func (l *lister) detailShown() bool {
	return l.paneOpen() && (l.detail != nil || l.lay.Gone()) && l.index() >= 0
}

// typing reports whether focus is on an inline input row without modal overlays.
func (l *lister) typing() bool {
	if l.input == nil || l.capture != nil || l.ask != nil || l.edit != nil || l.bar.Active() {
		return false
	}
	i := l.index()
	return i >= 0 && l.input.row(i)
}

// cell returns the active inline edit descriptor for cell or row input, or nil.
func (l *lister) cell() *render.Edit {
	if l.edit != nil {
		return &render.Edit{Col: l.edit.col, Text: l.edit.in.Value(), Cursor: l.edit.in.Cursor(), Selected: l.edit.in.Whole()}
	}
	if l.typing() && l.input.text != "" {
		return &render.Edit{Col: l.input.col, Text: l.input.text, Cursor: l.input.field().Cursor()}
	}
	return nil
}

// took updates row input or refreshes filtered rows after a text edit.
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

// typingInto returns the active text field (cell edit, filter, or row input), or nil.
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

// selectRow moves the cursor to data row i and reports whether it is visible.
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

// leftover forwards unhandled printable characters to spec.Typed.
func (l *lister) leftover(text string) tea.Cmd {
	if l.typed != nil {
		return l.typed(l, text, false)
	}
	return nil
}

// moves reports whether msg only moves the cursor or scrolls without changing shared state.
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
			// Home and End in an empty search field jump to the first and last rows.
			in := l.typingInto()
			return in != nil && in == l.bar.input() && in.Empty()
		}
	}
	return false
}

// clickRuns reports whether clicking the selected row invokes its primary action.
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

// fresh re-reads rows when stale, changed, or every second while not editing a cell.
func (l *lister) fresh() {
	if l.edit == nil && (!l.loaded || l.read != news.Load() || time.Since(l.readAt) >= time.Second || l.bar.Query() != l.sifted) {
		l.refresh()
	}
}

// refresh re-reads rows and updates filtering and selection.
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
	// Re-render when cells change or when re-read rows update an open detail pane.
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

// retell updates cached intro and empty-state strings, returning true if changed.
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
	// Start the loading spinner animation timer when entering Loading state.
	if empty == Loading && l.emptyText != Loading {
		l.readingSince, l.spun = time.Now(), 0
	}
	l.emptyText, l.introText, l.introFactsText = empty, slices.Clone(intro), slices.Clone(facts)
	l.textsRev++
	return true
}

// reading reports whether the list is showing the loading spinner.
func (l *lister) reading() bool {
	return len(l.shown) == 0 && l.empty != nil && l.emptyText == Loading && l.bar.Query() == ""
}

// Animate advances the loading spinner frame and reports whether it changed.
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

// Awake reports whether the loading spinner is active.
func (l *lister) Awake() bool { return l.reading() }

// sift filters rows by search terms, lazily caching lowercase text.
func (l *lister) sift(terms []string) bool {
	rows := l.data.rows
	if len(terms) > 0 && !l.unranked && (!l.lowerOK || l.lowerVer != l.data.ver || len(l.lower) != len(rows)) {
		l.lower = l.lower[:0]
		for _, r := range rows {
			l.lower = append(l.lower, l.data.lowerOf(r))
		}
		l.lowerVer, l.lowerOK = l.data.ver, true
	}
	// Lowercase extra words once per row-version and column-visibility state.
	stale := !l.wordedOK || l.wordedSaid != l.said || l.wordedCols != l.colsRev || len(l.worded) != len(rows)
	if len(terms) > 0 && !l.unranked && l.words != nil && stale {
		l.worded = l.worded[:0]
		for i := range rows {
			l.worded = append(l.worded, strings.ToLower(l.words(i)))
		}
		l.wordedSaid, l.wordedCols, l.wordedOK = l.said, l.colsRev, true
	}
	shown := make([]int, 0, len(rows))
	if l.unranked {
		for i := range rows {
			shown = append(shown, i)
		}
	} else if l.ranked && len(terms) > 0 {
		shown = l.rank(rows, terms)
	} else {
		for i := range rows {
			if len(terms) == 0 {
				shown = append(shown, i)
				continue
			}
			// Match each space-free term within either cell text or extra words.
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

// rank returns the rows every term fuzzily matches, best match first; equal scores keep row order. A term may match any cell or the
// row's extra words.
func (l *lister) rank(rows [][]string, terms []string) []int {
	type scored struct {
		row   int
		score float64
	}
	var hits []scored
	f := newFuzzy(terms)
	for i, r := range rows {
		for _, cell := range r {
			f.add(ansi.Strip(cell))
		}
		if l.words != nil {
			f.add(l.worded[i])
		}
		if score, ok := f.score(); ok {
			hits = append(hits, scored{row: i, score: score})
		}
	}
	slices.SortStableFunc(hits, func(a, b scored) int { return cmp.Compare(b.score, a.score) })
	shown := make([]int, len(hits))
	for i, hit := range hits {
		shown[i] = hit.row
	}
	return shown
}

// reflow rebuilds flow lines when wrapping width or column layout changes.
func (l *lister) reflow(tw int) {
	if tw != l.flowW || l.flowLay != l.layRev {
		l.flowW, l.flowLay, l.flowed = tw, l.layRev, l.flowOf(tw, l.tall)
	}
}

// tall returns the wrapped line height of data row i for the current column layout.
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

// index returns the selected data row index, or -1 if empty.
func (l *lister) index() int {
	if l.sel < 0 || l.sel >= len(l.shown) {
		return -1
	}
	return l.shown[l.sel]
}

// editCell opens an inline editor on col with initial text.
func (l *lister) editCell(col int, initial string, done func(l *lister, text string) tea.Cmd) {
	in := field.New(initial)
	in.SelectAll()
	l.edit, l.onDone = &cellEdit{col: col, in: in}, done
	l.rev++
}

// unfilter closes the filter bar, clears its query, and re-filters rows.
func (l *lister) unfilter() {
	l.bar.Close()
	l.rev++
	l.refresh()
}

// confirm shows an inline confirmation prompt along the bottom.
func (l *lister) confirm(q Question, yes func() tea.Cmd) {
	l.ask = &question{Question: q, yes: yes}
	l.rev++
}

// Editing reports whether an inline cell edit is active.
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
		// Ignore clicks on rows covered by a tall footer prompt.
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

// Grabs reports whether pressing (x, y) grabs a row or detail scrollbar thumb.
func (l *lister) Grabs(x, y int) bool {
	if l.edit != nil || l.capture != nil || l.ask != nil || y >= l.sight {
		return false
	}
	if l.onRail(x, y) && l.rail().OnTrack(y-l.railTop) {
		return true
	}
	return l.detailShown() && l.pane.grabs(x, y, l.w, l.env)
}

// act dispatches a keymap action across modal prompts, edits, filter, detail, navigation, and spec handlers.
func (l *lister) act(id string) tea.Cmd {
	// Map palette navigation keys to list navigation when no modal overlay is active.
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
	// Detail scroll actions do not alter table rows.
	if l.pane.act(id) {
		return nil
	}
	if in := l.typingInto(); in != nil && strings.HasPrefix(id, "text.") {
		// Home and End in an empty search bar jump to the first and last rows.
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

// footing returns the footer row count reserved when standalone (0 when hosted by a Hub).
func (l *lister) footing() int {
	if l.hosted {
		return 0
	}
	return footRows
}

// footText returns footer prompt lines when standalone (nil when hosted by a Hub).
func (l *lister) footText(w int) []string {
	if l.hosted {
		return nil
	}
	return l.prompted(w)
}

// host marks the list as hosted by a Hub.
func (l *lister) host() {
	if !l.hosted {
		l.hosted = true
		l.rev++
	}
}

// prompting reports whether a key capture or confirmation prompt is active.
func (l *lister) prompting() bool { return l.capture != nil || l.ask != nil }

// prompted returns wrapped lines for the active key capture or confirmation prompt.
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

// foundCount formats the localized match count label.
func foundCount(n int, number string) string { return lang.N(n, "%s found", "%s found", number) }

// field renders the filter bar row, reserving fixed room for the widest pluralized total count.
func (l *lister) field(w int) string {
	if len(l.data.rows) == 0 && !(l.remoteSearch && l.bar.Shown()) {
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

// onBar reports whether row y is the filter bar row.
func (l *lister) onBar(y int) bool { return l.barred && y == l.barY }

// opening renders and caches intro lines and facts, preserving the maximum row height seen at width w.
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
	// Separate intro text and facts with a gap.
	lines := render.Blocks(intro, facts)
	if len(lines) > 0 {
		lines = append(lines, gaps()...)
	}
	l.openW, l.openN = w, heldCount(l.openW == w, l.openN, len(lines))
	lines = heldRows(lines, l.openN)
	l.opened = openShot{ok: true, w: w, look: look, rev: l.textsRev, lines: lines}
	return lines
}

// heldCount keeps the maximum opening row count at the same width to avoid vertical jumps.
func heldCount(same bool, had, now int) int {
	if !same {
		return now
	}
	return max(had, now)
}

// heldRows pads opening lines with blank rows to at least n rows.
func heldRows(lines []string, n int) []string {
	if len(lines) >= n {
		return lines
	}
	return append(slices.Clone(lines), make([]string, n-len(lines))...)
}

// flowLine represents a single rendered line below the table header: a row line, group heading, or spacer.
type flowLine struct {
	// row is the shown row index, or -1 for headings and spacers.
	row int
	// part is the wrapped line offset within the row (0 for headings and spacers).
	part int
	// heading is the heading text on a heading line, or empty otherwise.
	heading string
}

// flowOf builds flow lines for all shown rows, inserting group headings and spacers unless filtered.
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

// scroll computes the first visible flow line, revealing the selection only when reveal is set.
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
	// Keep a group heading and its spacer visible when scrolling to its first row.
	for lead := at; lead > 0 && flow[lead-1].row < 0 && end-(lead-1) < body; lead-- {
		top = min(top, lead-1)
	}
	return min(max(top, 0), last)
}

// layoutAt fits visible columns into width w and reports whether any staying column wraps.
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

// arrange recomputes column widths when width, cells, shown rows, or columns change.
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

// measure returns the header and flow line counts at width w.
func (l *lister) measure(w int) (head, flow int) {
	l.arrange(textWidth(w))
	l.reflow(textWidth(w))
	return len(l.painter(w, l.env.Theme, lookOf(l.env.Theme)).Titles()), len(l.flowed)
}

// painter returns or rebuilds the render.Grid for the current layout, width, and theme.
func (l *lister) painter(w int, t theme.Theme, look look) *render.Grid {
	key := gridKey{laid: l.layRev, w: w, look: look}
	if l.grid == nil || l.gridFor != key {
		l.grid, l.gridFor = render.NewGrid(l.cols, l.widths, space.Lead, lineWidth(w), t), key
		l.shots, l.headings = nil, map[string]string{}
	}
	return l.grid
}

// rowLines renders or retrieves cached lines for shown row at.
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

// headingLine renders and caches a group heading line at width w.
func (l *lister) headingLine(heading string, w int, t theme.Theme) string {
	if line, ok := l.headings[heading]; ok {
		return line
	}
	line := lined(render.Group(heading, t), w)
	l.headings[heading] = line
	return line
}

// told builds detail pane lines from hidden overflow columns and spec.Detail, deduplicating identical cells.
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

// shownIn reports whether any detail line already displays cell text.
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

// detailOf caches and returns detail lines for row i at width w.
func (l *lister) detailOf(i, w int) []string {
	if d := &l.detailed; d.ok && d.i == i && d.said == l.said && d.laid == l.layRev && d.w == w {
		return d.lines
	}
	lines := l.told(i, w)
	l.detailed = detailShot{ok: true, i: i, w: w, said: l.said, laid: l.layRev, lines: lines}
	return lines
}

// View renders the table, returning the cached output if state and dimensions are unchanged.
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

// draw lays out opening rows, filter bar, headers, visible rows, scrollbar, detail pane, and footer.
func (l *lister) draw(w, h int, t theme.Theme, look look) string {
	origH := h
	l.w, l.h = w, h
	if narrow(w) {
		l.vacate()
		return blank(h)
	}
	head := slices.Clone(l.opening(w))
	// Lay out columns first since header and row line heights depend on column widths.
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
	// Lay out body above reserved footer rows; tall prompts overlay bottom rows without relayout.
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
	// Shrink detail pane before expanding viewport height so minimum table rows stay visible.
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
	// Track visible row range and the selected row's vertical offset.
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
	// Render only visible rows using per-row cache.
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
	// Add a scrollbar for overflowing rows unless outer scrolling is active.
	l.railTop, l.railRows = l.lead+l.head, inView
	if l.railShown {
		rows = l.side.Lay(l.rail(), rows, w, t)
	}
	lines = append(lines, rows...)
	// Render the detail pane below a divider when space permits.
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

// vacate clears cached layout and hit-test state on panes too narrow to render text.
func (l *lister) vacate() {
	l.barred, l.railed, l.railShown = false, false, false
	l.railGrip.Drop()
	l.lineRows, l.start, l.seen, l.railRows = nil, 0, 0, 0
	l.lead, l.head, l.sight = 0, 0, 0
	l.pane.hide()
}

// vacancy returns the centered loading spinner or empty-state text.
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

// Status returns the tab status followed by hidden row counts above and below.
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

// Cursor returns the terminal cursor position for the active filter bar or inline edit.
func (l *lister) Cursor() *tea.Cursor {
	if l.bar.Active() && l.barred && l.edit == nil && l.capture == nil && l.ask == nil {
		return tea.NewCursor(l.bar.CursorX(), l.barY)
	}
	ed := l.cell()
	if ed == nil || l.grid == nil || l.index() < 0 {
		return nil
	}
	// Position cursor within the edited cell, hiding it if covered by a tall footer.
	x, line := l.grid.EditSpot(*ed, l.grid.Height(l.data.rows[l.index()]))
	y := l.lead + l.head + l.selY + line
	if x < 0 || y >= l.sight || l.selY+line >= len(l.lineRows) || l.lineRows[l.selY+line] != l.sel {
		return nil
	}
	return tea.NewCursor(x, y)
}

// Hints returns footer action hints for active prompts or the selected row.
func (l *lister) Hints() []wm.Hint {
	if hints, up := l.prompt(); up {
		return hints
	}
	return l.buttons()
}

// prompt returns action hints for active key capture, confirmation, or cell edit, or false if inactive.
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

// buttons returns footer action hints for the selected row.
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

// paneRows computes and caches the maximum detail pane height across rows at width w.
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
		// Cache wrapped details by pointer on large tables and clear oversized caches.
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

// needOf wraps detail lines at width w, caching by slice pointer on large tables.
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

// toggleDetail toggles the detail pane and records explicit closure for auto-opened overflow panes.
func toggleDetail(l *lister, _ int) tea.Cmd {
	open := !l.paneOpen()
	l.expanded, l.shut = open, !open
	l.rev++
	return nil
}
