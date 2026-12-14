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

// ListSpec configures a filterable table card with columns, detail pane, and keymap actions.
type ListSpec struct {
	Title, Glyph, Key string
	// Context is the list's primary keymap context.
	Context string
	// Shared lists keymap contexts active on all rows, including input rows.
	Shared []string
	// Primary is the action invoked when clicking the selected row.
	Primary string
	Columns []render.Column
	// Rows returns table rows; returning the same slice signals no changes so sorting, measuring, and painting are skipped.
	Rows   func() [][]string
	Detail func(i int) []string
	// Facts returns labeled key-value metadata for row i, rendered in two columns below Detail.
	Facts   func(i int) []render.Fact
	Actions map[string]func(l *List, i int) tea.Cmd
	// Free marks actions that apply without a selected row.
	Free map[string]bool
	// Hints returns footer action hints for row i (-1 if empty); nil exposes all context actions.
	Hints func(l *List, i int) []wm.Hint
	// Empty returns static placeholder text when empty (or cards.Loading for a spinner), never error text.
	Empty   func() string
	OnFocus func(l *List) tea.Cmd
	// Follow keeps the cursor anchored on the newest row while positioned there.
	Follow bool
	// Status returns summary text placed before hidden scroll counts in the frame footer.
	Status func() string
	// Typed handles unbound printable keys or pastes when the table is active.
	Typed func(l *List, text string, pasted bool) tea.Cmd
	// Input configures an inline editable row active while selected.
	Input *ListInput
	// Searched runs whenever the filter query changes.
	Searched func(l *List, query string) tea.Cmd
	// Pick enables pick-list mode where typing filters rows and Enter runs Primary on the selection.
	Pick bool
	// Unranked preserves Rows() order without client-side filtering or best-match cursor jumping.
	Unranked bool
	// Intro returns static header lines above the table; its row count at a given width is preserved while open.
	Intro func() []string
	// IntroFacts returns static labeled key-value metadata laid out in two columns below Intro.
	IntroFacts func() []render.Fact
	// Group returns row i's group heading; consecutive rows sharing a heading are grouped unless filtered.
	Group func(i int) string
	// Words returns extra searchable text for row i beyond its visible cells.
	Words func(i int) string
	// Layout returns dynamic column definitions; nil uses Columns.
	Layout func() []render.Column
}

// ListInput configures an inline editable row inside a List.
type ListInput struct {
	// Row reports whether data row i is the editable input row.
	Row func(i int) bool
	// Col is the editable cell column index.
	Col int
	// Contexts lists keymap contexts active on the input row before cell editing keys.
	Contexts []string
	// Done receives the trimmed input text on submit.
	Done func(l *List, text string) tea.Cmd
	// Cancel runs on edit cancel, or clears the text if nil.
	Cancel func(l *List) tea.Cmd
}

// List is a table card with filtering, detail pane, and keymap actions.
type List struct {
	*lister
	// searched handles filter query changes when configured.
	searched func(l *List, query string) tea.Cmd
	pick     bool
	// layout returns dynamic column specs, or nil if static.
	layout func() []render.Column
	// watched tracks Watched groups containing this list; left tracks removal on close.
	watched []*Watched
	left    bool
	// firsts caches lowercase first word cells for pick-list best-match ranking.
	firsts     []string
	firstsRead []bool
	firstsOf   uint64
}

// Watched groups active lists for bulk refresh until they close.
type Watched struct {
	lists []*List
}

// Add registers list for bulk refresh.
func (w *Watched) Add(list *List) {
	if !slices.Contains(list.watched, w) {
		list.watched = append(list.watched, w)
	}
	if !slices.Contains(w.lists, list) {
		w.lists = append(w.lists, list)
	}
}

// Refresh recomputes rows on all watched lists.
func (w *Watched) Refresh() {
	for _, list := range slices.Clone(w.lists) {
		list.Refresh()
	}
}

// Lists returns a copy of currently watched lists.
func (w *Watched) Lists() []*List {
	return slices.Clone(w.lists)
}

// Closed unregisters the list from watchers and resets open intro row height.
func (l *List) Closed() tea.Cmd {
	for _, w := range l.watched {
		w.lists = slices.DeleteFunc(w.lists, func(have *List) bool { return have == l })
	}
	l.left = len(l.watched) > 0
	l.openW = 0
	return nil
}

// Window manager interfaces implemented by List.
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

// NewList creates a List from spec.
func NewList(env *Env, spec ListSpec) *List {
	l := &List{lister: &lister{env: env, title: spec.Title, glyph: spec.Glyph, id: spec.Key, ctx: spec.Context, primary: spec.Primary, cols: spec.Columns, rows: spec.Rows, detail: spec.Detail, free: spec.Free, empty: spec.Empty, follow: spec.Follow, reveal: true},
		pick: spec.Pick}
	l.bar.pinned = spec.Pick
	// Pick lists rank fuzzy matches best first as a person types, like the command palette.
	l.ranked = spec.Pick && !spec.Unranked
	l.unranked = spec.Unranked
	l.remoteSearch = spec.Searched != nil
	if spec.Facts != nil {
		l.detail = func(i int) []string { return l.withFacts(spec.Detail, spec.Facts(i), i) }
	}
	// Search reads all cells including columns hidden by narrow widths.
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

// withFacts combines row i's detail lines with two-column rendered facts at the current width.
func (l *List) withFacts(detail func(int) []string, facts []render.Fact, i int) []string {
	var lines []string
	if detail != nil {
		lines = detail(i)
	}
	return render.Blocks(lines, render.Facts(facts, textWidth(l.w), l.env.Theme))
}

// Update processes messages and updates pick-list best-match selection as the filter changes.
func (l *List) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	l.count(msg)
	// Re-register and refresh when a closed watched list regains focus.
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

// count increments revision on input events and triggers Stir for non-navigation messages.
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

// searchedSince invokes l.searched if the filter query changed since before.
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
				if !l.unranked {
					l.selectBest(strings.ToLower(q))
				}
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

// pickAccept is the search bar accept action used by pick lists to invoke the primary row action.
const pickAccept = "search.accept"

// accepted returns the action ID invoked by pickAccept, or empty if the first button is label-only.
func (l *List) accepted(buttons []wm.Hint) string {
	if l.hints != nil && len(buttons) > 0 {
		return buttons[0].Action
	}
	return l.primary
}

// Hints returns footer action hints, attaching pickAccept as a secondary shortcut on the accepted button in pick lists.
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
	// Clone hints before modifying because the caller may reuse the same slice.
	hints = slices.Clone(hints)
	hints[at].By = pickAccept
	return hints
}

// Answers reports whether action id is handled by the list in its current state.
func (l *List) Answers(id string) bool {
	if l.ctx == "" {
		return true
	}
	if a, ok := l.env.Keys.Action(id); !ok || a.Context != l.ctx {
		return true
	}
	// Free actions apply regardless of row selection or hint visibility.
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

// selectBest selects the shown row whose first word cell best matches q (exact, prefix, then word prefix).
func (l *List) selectBest(q string) {
	// Cache each row's first word cell once per rows version.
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

// View updates dynamic columns if needed and renders the table.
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

// Shows reports whether column c is currently visible within the pane width.
func (l *List) Shows(c int) bool {
	return c < 0 || c >= len(l.lay.Left) || !l.lay.Left[c]
}

// Filter opens the filter bar with text and updates shown rows.
func (l *List) Filter(text string) {
	l.bar.Open()
	l.bar.input().Insert(text)
	l.rev++
	l.refresh()
}

// Filtered reports whether a non-empty filter query is active.
func (l *List) Filtered() bool { return l.bar.Query() != "" }

// Query returns the current filter text.
func (l *List) Query() string { return l.bar.Query() }

// Found returns the data row indices matching the current filter.
func (l *List) Found() []int { return slices.Clone(l.shown) }

// Retitle updates the list title shown in its hub breadcrumb trail.
func (l *List) Retitle(title string) { l.title = title }

// Refresh recomputes the table rows.
func (l *List) Refresh() { l.refresh() }

// Index returns the selected data row index, or -1 if empty.
func (l *List) Index() int { return l.index() }

// Select moves the cursor to data row i and reports whether it is visible.
func (l *List) Select(i int) bool { return l.selectRow(i) }

// Move shifts the cursor by d rows within shown rows.
func (l *List) Move(d int) {
	l.sel = min(max(l.sel+d, 0), max(len(l.shown)-1, 0))
	l.reveal = true
	l.rev++
}

// DetailShown reports whether the detail pane is open.
func (l *List) DetailShown() bool { return l.detailShown() }

// Typed returns the current input row text.
func (l *List) Typed() string {
	if l.input == nil {
		return ""
	}
	return l.input.text
}

// SetTyped replaces the input row text.
func (l *List) SetTyped(text string) {
	if l.input != nil {
		l.input.text = text
		l.rev++
	}
}

// ToggleDetail toggles the selected row's detail pane.
func (l *List) ToggleDetail() tea.Cmd { return toggleDetail(l.lister, l.index()) }

// Rows returns the total row height of the list at width w, or at least hubLeast when empty.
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

// detailRows is the maximum height reserved for the detail pane during auto-sizing.
const detailRows = 8

// Capture prompts for a single key chord and passes it to done.
func (l *List) Capture(asking string, done func(chord string) tea.Cmd) {
	l.asking = asking
	l.capture = func(_ *lister, chord string) tea.Cmd { return done(chord) }
	l.rev++
}

// Confirm displays an inline confirmation prompt along the bottom and runs yes on confirm.
func (l *List) Confirm(q Question, yes func() tea.Cmd) { l.confirm(q, yes) }

// Rest dims the selection highlight into a passive marker when the list is unfocused.
func (l *List) Rest(on bool) {
	if l.rest != on {
		l.rest = on
		l.rev++
	}
}

// idle reports whether the list has no active prompt, key capture, edit, or filter text.
func (l *List) idle() bool {
	return l.ask == nil && l.capture == nil && l.edit == nil && !l.typing() && l.Query() == ""
}
