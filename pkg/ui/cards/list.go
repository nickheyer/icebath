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
	Rows   func() [][]string
	Detail func(i int) []string
	// Facts returns row i's labeled values, which the detail pane lays out in two columns at its text width (render.Facts), a gap under
	// the row's Detail lines. A list without facts leaves it nil
	Facts   func(i int) []render.Fact
	Actions map[string]func(l *List, i int) tea.Cmd
	// Free marks the actions that apply without a row under the cursor
	Free map[string]bool
	// Hints returns the buttons for the cursor's row, -1 when there is no row, and enter presses the first button. Enter presses a later
	// button instead while the keymap binds enter to that button's action in the list's contexts. When nil, every action in the context is
	// a button
	Hints func(l *List, i int) []wm.Hint
	// Empty returns the static text in place of the rows while there are none, such as "No jobs yet.", or cards.Loading while the rows are
	// read, which shows beside a spinner. It never has an error's words: a read that failed shows a static text, such as tui.Waiting
	// gives, and the screen raises the reason as a toast
	Empty   func() string
	OnFocus func(l *List) tea.Cmd
	// Follow keeps the cursor on the newest row while it sits there
	Follow bool
	// Status returns the frame's trailer text, before the hidden row counts of a scrolled table
	Status func() string
	// Typed takes text typed or pasted while the table has the keys: an unbound printable key or a paste
	Typed func(l *List, text string, pasted bool) tea.Cmd
	// Input is a row that takes typing in place while the cursor sits on it. A table without such a row leaves it nil
	Input *ListInput
	// Searched runs when the search words change: when a search starts, when its words change, or when the search clears
	Searched func(l *List, query string) tea.Cmd
	// Pick makes a pick list: typing filters it from the first letter, and enter runs Primary on the highlighted row. While the filter is
	// empty, a number presses a numbered button
	Pick bool
	// Intro returns the lines above the rows about the list, such as the item being chosen, wrapped to the width. The lines should not
	// change while the list is open, because every row sits under them: the list keeps their largest row count at a width and pads shorter
	// lines, so text that changes goes in the rows, the detail, the frame's status or a toast
	Intro func() []string
	// IntroFacts returns labeled values about the list, which the list lays out in two columns at its text width under the Intro lines
	// (render.Facts). Like Intro, they must not change while the list is open, and they share the row count that the Intro lines keep. A
	// list without them leaves it nil
	IntroFacts func() []render.Fact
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

// List is a table card with a filter bar, a detail pane and keymap actions, which an extension drives through its spec.
type List struct {
	*lister
	// searched runs when the search words change, and it is nil when the list's owner ignores them
	searched func(l *List, query string) tea.Cmd
	pick     bool
	// layout returns the current columns and stays nil while the columns are fixed
	layout func() []render.Column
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

// Closed runs when the list's hub says that the list left, and the watchers that redrew it with other lists forget it. The opening rows
// take their count again the next time the list shows, because the list opens again then.
func (l *List) Closed() tea.Cmd {
	for _, w := range l.watched {
		w.lists = slices.DeleteFunc(w.lists, func(have *List) bool { return have == l })
	}
	l.left = len(l.watched) > 0
	l.openW = 0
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
	wm.Typer
	wm.Selectable
	wm.Answerer
	wm.Animator
	wm.Waker
	Closer
} = (*List)(nil)

// NewList builds the table from the spec, and each action receives the list and the cursor's row.
func NewList(env *Env, spec ListSpec) *List {
	l := &List{lister: &lister{env: env, title: spec.Title, glyph: spec.Glyph, id: spec.Key, ctx: spec.Context, primary: spec.Primary, cols: spec.Columns, rows: spec.Rows, detail: spec.Detail, free: spec.Free, empty: spec.Empty, follow: spec.Follow, reveal: true},
		pick: spec.Pick}
	l.bar.pinned = spec.Pick
	if spec.Facts != nil {
		l.detail = func(i int) []string { return l.withFacts(spec.Detail, spec.Facts(i), i) }
	}
	// A search reads every cell, a left column's cells too, because a row's content does not change with the width
	l.intro, l.introFacts, l.group, l.words = spec.Intro, spec.IntroFacts, spec.Group, spec.Words
	l.layout = spec.Layout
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
	l.status, l.shared = spec.Status, spec.Shared
	l.searched = spec.Searched
	if spec.Typed != nil {
		l.typed = func(_ *lister, text string, pasted bool) tea.Cmd { return spec.Typed(l, text, pasted) }
	}
	if in := spec.Input; in != nil {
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

// withFacts returns row i's detail lines, then a gap and the row's facts laid out at the text width of the pane being drawn. The list
// reads a detail only while it draws, after it took the pane's width, and a new width lays the columns out again, which reads every detail
// again.
func (l *List) withFacts(detail func(int) []string, facts []render.Fact, i int) []string {
	var lines []string
	if detail != nil {
		lines = detail(i)
	}
	return render.Blocks(lines, render.Facts(facts, textWidth(l.w), l.env.Theme))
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
			if m.ID == pickAccept {
				return l, l.act(l.accepted(l.buttons()))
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

// pickAccept is the search bar's accept action. A pick list's bar never closes, so the list runs a row button on that action instead.
const pickAccept = "search.accept"

// accepted returns the action that a pick list runs on pickAccept, given the buttons for the cursor's row: the first of the list's own
// buttons, which is lit, otherwise the primary action. It is empty when the first button is only a word, such as a locked row button.
func (l *List) accepted(buttons []wm.Hint) string {
	if l.hints != nil && len(buttons) > 0 {
		return buttons[0].Action
	}
	return l.primary
}

// Hints returns the table's buttons. In a pick list, the button that pickAccept runs (accepted) names that action as its second action
// (wm.Hint.By), so the button shows the key that the keymap gives the action while that key reaches it.
func (l *List) Hints() []wm.Hint {
	if hints, up := l.prompt(); up {
		return hints
	}
	hints := l.buttons()
	if !l.pick {
		return hints
	}
	run := l.accepted(hints)
	at := slices.IndexFunc(hints, func(h wm.Hint) bool { return h.Action == run })
	if run == "" || at < 0 {
		return hints
	}
	// The list's own buttons may be the same slice on every call, so the button is changed in a copy
	hints = slices.Clone(hints)
	hints[at].By = pickAccept
	return hints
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
		l.reveal = true
		l.rev++
	}
}

// Picks reports whether the list is a pick list.
func (l *List) Picks() bool { return l.pick }

// View paints the list. A list with columns that change with its content takes its current columns first, and the lister fits them to
// the width: every column whole, the columns that do not fit leaving by rank with their cells shown in the selected row's detail pane.
func (l *List) View(w, h int) string {
	if l.layout != nil {
		if cols := l.layout(); !slices.Equal(cols, l.cols) {
			l.cols = cols
			l.colsRev++
			l.resift = true
			l.refresh()
		}
	}
	return l.lister.View(w, h)
}

// Shows reports whether spec column c showed at the last paint, false once it left the width. Before the first paint, every column counts
// as shown.
func (l *List) Shows(c int) bool {
	return c < 0 || c >= len(l.lay.Left) || !l.lay.Left[c]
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
	l.reveal = true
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
// the headings between them, the detail pane under its rule, and the rows kept for the foot. A list without rows counts its opening rows,
// its empty text and the rows kept for the foot, and at least a hub's smallest height.
func (l *List) Rows(w int) int {
	l.fresh()
	keep := l.footing()
	if len(l.data.rows) == 0 {
		said := strings.Count(render.Wrap(l.vacancy(l.env.Theme), textWidth(w)), "\n") + 1
		return max(hubLeast, len(l.opening(w))+said+keep)
	}
	head, flow := l.measure(w)
	n := len(l.opening(w)) + 1 + space.Gap + head + flow
	if pane := l.paneRows(w, 2*detailRows); pane > 0 {
		n += ruled + pane
	}
	return n + keep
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
