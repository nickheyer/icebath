package cards

import (
	"cmp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Readable is a text that a reader moves through: its rows as plain text, the visible window of rows, and where its prompts and blocks
// start and end.
type Readable interface {
	// ReadRows returns the text's row count
	ReadRows() int
	// ReadRow returns a row's plain text
	ReadRow(i int) string
	// ReadWindow returns the first visible row and the visible row count
	ReadWindow() (top, height int)
	// ReadScroll scrolls so that the row is the first visible row
	ReadScroll(top int)
	// ReadPrompt returns the nearest prompt's row before the row for a negative step, or after it for a positive step. It returns false
	// when there is no prompt in that direction
	ReadPrompt(from, d int) (int, bool)
	// ReadBlock returns the first row, and the row after the last row, in the message or command output around the row
	ReadBlock(row int) (int, int)
}

// Searchable is a text that a search reads away from the UI loop, such as a long scrollback. ReadAll returns the row count and a function
// that reads one row, both taken on the UI loop, and the function is safe to call from another goroutine. The text is a window manager
// card, which receives the matches.
type Searchable interface {
	wm.Card
	ReadAll() (rows int, row func(i int) string)
}

// ReaderFound has the matches that a search over a Searchable text found away from the UI loop. It is addressed to the text's card, which
// passes the matches to its reader's Found on the UI loop.
type ReaderFound struct {
	reader *Reader
	card   wm.Card
	search int
	hits   []readHit
}

func (m ReaderFound) Addressee() wm.Card { return m.card }

// readHit is a search match in one row: the row, its first cell column and the column after its last cell.
type readHit struct {
	row, from, to int
}

// Reader is the reading mode over a text: a cursor row that the reading keys move, jumps between prompts, a search with its matches, a
// row selection and copying. It works the same for a transcript, a terminal's scrollback and a long text.
type Reader struct {
	src  Readable
	keys *keys.Map
	on   bool
	// cursor is the cursor's row
	cursor int
	// anchor is the selection's first row, and -1 while nothing is selected
	anchor int
	// typing is the query being typed, and nil while no search is typed
	typing *field.Field
	// back reports whether the typed or last search goes upward
	back  bool
	query string
	// hits has the matches in row order
	hits []readHit
	// hit is the cursor's last match
	hit int
	// search counts the searches, which tells the last search's matches apart from older matches, and finding reports whether its matches
	// are awaited
	search  int
	finding bool
}

// NewReader returns a reader over a text, not reading yet.
func NewReader(src Readable, km *keys.Map) *Reader {
	return &Reader{src: src, keys: km, anchor: -1}
}

// Active reports whether the reader has the keys.
func (r *Reader) Active() bool { return r.on }

// Typing reports whether a search query is being typed.
func (r *Reader) Typing() bool { return r.typing != nil }

// Start starts reading at the last visible row, with a search being typed when find is true.
func (r *Reader) Start(find bool) {
	top, height := r.src.ReadWindow()
	r.on, r.anchor, r.hit = true, -1, -1
	r.cursor = min(max(top+height-1, 0), max(r.src.ReadRows()-1, 0))
	r.typing = nil
	if find {
		r.typing, r.back = field.New(""), true
	}
}

// Stop stops reading and drops the search and the selection.
func (r *Reader) Stop() {
	r.on, r.typing, r.anchor, r.query, r.hits = false, nil, -1, "", nil
	r.search, r.finding = r.search+1, false
}

// Contexts returns the keymap contexts while reading: the search keys and the field keys while a query is typed, otherwise the reading
// keys.
func (r *Reader) Contexts() []string {
	if r.typing != nil {
		return []string{keys.Search, keys.Text}
	}
	return []string{keys.View}
}

// reveal keeps the cursor's row visible, scrolling the least.
func (r *Reader) reveal() {
	rows := r.src.ReadRows()
	r.cursor = min(max(r.cursor, 0), max(rows-1, 0))
	top, height := r.src.ReadWindow()
	switch {
	case r.cursor < top:
		r.src.ReadScroll(r.cursor)
	case r.cursor >= top+height:
		r.src.ReadScroll(r.cursor - height + 1)
	}
}

// move moves the cursor by n rows.
func (r *Reader) move(n int) {
	r.cursor += n
	r.reveal()
}

// Take adds typed or pasted text to the query being typed, and reports whether the reader used it.
func (r *Reader) Take(msg tea.Msg) bool {
	if r.typing == nil {
		return r.on
	}
	r.typing.Take(msg)
	return true
}

// Action runs a reading key and reports whether the reader took it. The text's owner handles the key that starts reading.
func (r *Reader) Action(id string) (tea.Cmd, bool) {
	if !r.on {
		return nil, false
	}
	if r.typing != nil {
		switch id {
		case "search.accept":
			r.query = strings.TrimSpace(r.typing.Value())
			r.typing = nil
			return r.find(), true
		case "search.close":
			r.typing = nil
		default:
			if strings.HasPrefix(id, "text.") {
				cmd, _ := r.typing.Action(id)
				return cmd, true
			}
		}
		return nil, true
	}
	_, height := r.src.ReadWindow()
	switch id {
	case "view.down":
		r.move(1)
	case "view.up":
		r.move(-1)
	case "view.page.down":
		r.move(max(height-1, 1))
	case "view.page.up":
		r.move(-max(height-1, 1))
	case "view.half.down":
		r.move(max(height/2, 1))
	case "view.half.up":
		r.move(-max(height/2, 1))
	case "view.top":
		r.cursor = 0
		r.reveal()
	case "view.bottom":
		r.cursor = r.src.ReadRows() - 1
		r.reveal()
	case "view.prompt.prev", "view.prompt.next":
		d := 1
		if id == "view.prompt.prev" {
			d = -1
		}
		row, ok := r.src.ReadPrompt(r.cursor, d)
		if !ok {
			return wm.Notify(lang.T("No more prompts."), wm.Info), true
		}
		r.cursor = row
		r.src.ReadScroll(row)
		r.reveal()
	case "view.search", "view.search.back":
		r.typing, r.back = field.New(r.query), id == "view.search.back"
	case "view.match.next":
		r.step(1)
	case "view.match.prev":
		r.step(-1)
	case "view.select":
		if r.anchor >= 0 {
			r.anchor = -1
		} else {
			r.anchor = r.cursor
		}
	case "view.copy":
		return r.copy(), true
	case "view.leave":
		switch {
		case r.anchor >= 0:
			r.anchor = -1
		case r.query != "":
			r.query, r.hits = "", nil
			r.search, r.finding = r.search+1, false
		default:
			r.Stop()
		}
	default:
		return nil, false
	}
	return nil, true
}

// find finds every case folded match for the query in the text, and the cursor goes to the first match in the search's direction. A text
// that can be read away from the UI loop is searched there, and the returned command sends its matches back. Any other text is searched
// here.
func (r *Reader) find() tea.Cmd {
	r.hits, r.hit = nil, -1
	r.search, r.finding = r.search+1, false
	q := strings.ToLower(r.query)
	if q == "" {
		return nil
	}
	if s, ok := r.src.(Searchable); ok {
		rows, row := s.ReadAll()
		search := r.search
		r.finding = true
		return func() tea.Msg { return ReaderFound{reader: r, card: s, search: search, hits: matches(q, rows, row)} }
	}
	r.hits = matches(q, r.src.ReadRows(), r.src.ReadRow)
	r.step(1)
	return nil
}

// Found takes the matches that a search found away from the UI loop, unless reading stopped or another search began since. The cursor
// goes to the first match unless a new query is being typed.
func (r *Reader) Found(msg ReaderFound) {
	if msg.reader != r || msg.search != r.search || !r.finding {
		return
	}
	r.hits, r.finding = msg.hits, false
	if r.typing == nil {
		r.step(1)
	}
}

// matches returns the case folded matches for the lower case query in the rows, in row order.
func matches(q string, rows int, row func(i int) string) []readHit {
	var hits []readHit
	width := ansi.StringWidth(q)
	for i := range rows {
		text := strings.ToLower(row(i))
		for at := 0; ; {
			n := strings.Index(text[at:], q)
			if n < 0 {
				break
			}
			from := ansi.StringWidth(text[:at+n])
			hits = append(hits, readHit{row: i, from: from, to: from + width})
			at += n + len(q)
		}
	}
	return hits
}

// onRow returns the index of the row's first match and the index after its last match, found by halving, because the matches are in row
// order.
func (r *Reader) onRow(row int) (int, int) {
	from, _ := slices.BinarySearchFunc(r.hits, row, func(h readHit, row int) int { return cmp.Compare(h.row, row) })
	to := from
	for to < len(r.hits) && r.hits[to].row == row {
		to++
	}
	return from, to
}

// step moves to the next match in the search's direction, or against it for a negative step, wrapping around.
func (r *Reader) step(d int) {
	if len(r.hits) == 0 {
		return
	}
	if r.back {
		d = -d
	}
	next := -1
	if d > 0 {
		next = slices.IndexFunc(r.hits, func(h readHit) bool { return h.row > r.cursor })
		if next < 0 {
			next = 0
		}
	} else {
		for i := len(r.hits) - 1; i >= 0; i-- {
			if r.hits[i].row < r.cursor {
				next = i
				break
			}
		}
		if next < 0 {
			next = len(r.hits) - 1
		}
	}
	r.hit = next
	r.cursor = r.hits[next].row
	r.reveal()
}

// copy copies the selected rows, otherwise the message or command output under the cursor, and notifies the copied line count.
func (r *Reader) copy() tea.Cmd {
	from, to := r.src.ReadBlock(r.cursor)
	if r.anchor >= 0 {
		from, to = min(r.anchor, r.cursor), max(r.anchor, r.cursor)+1
		r.anchor = -1
	}
	var lines []string
	for row := from; row < to && row < r.src.ReadRows(); row++ {
		lines = append(lines, strings.TrimRight(r.src.ReadRow(row), " "))
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	text := strings.Join(lines, "\n")
	if strings.TrimSpace(text) == "" {
		return nil
	}
	label := lang.N(len(lines), "Copied %d line.", "Copied %d lines.", len(lines))
	return tea.Batch(clip.Copy(text), wm.Notify(label, wm.Success))
}

// CopySelection copies the rows selected in read mode, and reports false when none are.
func (r *Reader) CopySelection() (tea.Cmd, bool) {
	if !r.on || r.anchor < 0 {
		return nil, false
	}
	return r.copy(), true
}

// selected reports whether the row is in the selection.
func (r *Reader) selected(row int) bool {
	return r.anchor >= 0 && row >= min(r.anchor, r.cursor) && row <= max(r.anchor, r.cursor)
}

// Mark returns a rendered row with the reading marks over it: the cursor or the selection in its mark column and the matches lit, with
// its colors kept.
func (r *Reader) Mark(row int, line string, t theme.Theme) string {
	if !r.on {
		return line
	}
	from, to := r.onRow(row)
	for i := to - 1; i >= from; i-- {
		h := r.hits[i]
		st := lipgloss.NewStyle().Background(t.SteelBright).Foreground(t.On(t.SteelBright))
		if i == r.hit {
			st = lipgloss.NewStyle().Background(t.Accent).Foreground(t.Bg)
		}
		// The line splits around the match to light it, and its three parts join again whole
		line = ansi.Cut(line, 0, h.from) + st.Render(ansi.Strip(ansi.Cut(line, h.from, h.to))) + ansi.Cut(line, h.to, ansi.StringWidth(line))
	}
	mark := ""
	switch {
	case row == r.cursor:
		mark = lipgloss.NewStyle().Foreground(t.Accent).Bold(true).Render("▌")
	case r.selected(row):
		mark = lipgloss.NewStyle().Foreground(t.Ice).Render("┃")
	default:
		return line
	}
	// The mark takes every line's blank first column, and the line's text stays whole after it
	return mark + ansi.Cut(line, space.Mark, max(ansi.StringWidth(line), space.Mark))
}

// MarkBuffer puts the reading marks onto a painted window's cells, with text row top on the window's first row: the matches lit, and the
// cursor and selection rows tinted.
func (r *Reader) MarkBuffer(buf *uv.Buffer, top int, t theme.Theme) {
	if !r.on {
		return
	}
	w, h := buf.Width(), buf.Height()
	for y := range h {
		row := top + y
		from, to := r.onRow(row)
		for i := from; i < to; i++ {
			hit := r.hits[i]
			bg, fg := t.SteelBright, t.On(t.SteelBright)
			if i == r.hit {
				bg, fg = t.Accent, t.Bg
			}
			for x := hit.from; x < hit.to && x < w; x++ {
				if c := buf.CellAt(x, y); c != nil {
					c.Style.Bg, c.Style.Fg = bg, fg
				}
			}
		}
		// A program's rows have no margin to mark, so the cursor and the selection tint the whole row instead
		if row == r.cursor || r.selected(row) {
			tint := theme.Mix(t.Surface, t.Ice, 0.12)
			if row == r.cursor {
				tint = theme.Mix(t.Surface, t.Accent, 0.3)
			}
			for x := range w {
				if c := buf.CellAt(x, y); c != nil {
					c.Style.Bg = tint
				}
			}
		}
	}
}

// bandEdge is the number of blank columns at the right end of the reading band, which mirror the blank between the mark column and the
// band's words, like the terminal's other bands on the same row.
const bandEdge = space.Lead - space.Mark

// Caret returns the caret's column in the query on the band at width w while a query is typed, and -1 while none is or the band has no
// column for words between its blanks. It tells the column without painting the band.
func (r *Reader) Caret(w int) int {
	if r.typing == nil || w <= space.Lead+bandEdge {
		return -1
	}
	_, caret := r.typing.Line(w - space.Lead - bandEdge)
	return space.Lead + caret
}

// Line returns the band, w columns wide, naming the mode with the cursor's place, the search and the keys that matter, or the query with its
// caret while one is typed. The words start at space.Lead and end at least bandEdge blank columns before the band's end.
func (r *Reader) Line(w int, t theme.Theme) (string, int) {
	base := lipgloss.NewStyle().Background(t.Steel)
	if w <= space.Lead+bandEdge {
		// A band without a column for words between its blanks stays empty
		return base.Render(strings.Repeat(" ", max(w, 0))), -1
	}
	if r.typing != nil {
		lead := "/"
		if r.back {
			lead = "?"
		}
		// The search direction mark sits in the mark column, and the query starts at space.Lead
		text, caret := r.typing.Line(w - space.Lead - bandEdge)
		line := base.Foreground(t.Over(t.Steel, t.Accent)).Bold(true).Render(lead+strings.Repeat(" ", space.Lead-ansi.StringWidth(lead))) +
			base.Foreground(t.Over(t.Steel, t.Text)).Render(text)
		return line + base.Render(strings.Repeat(" ", max(w-ansi.StringWidth(line), 0))), space.Lead + caret
	}
	parts := []string{lang.T("READING"), lang.T("line %d of %d", r.cursor+1, r.src.ReadRows())}
	switch {
	case r.query != "" && r.finding:
		parts = append(parts, lang.T("searching for \"%s\"...", r.query))
	case r.query != "":
		n := len(r.hits)
		at := 0
		if r.hit >= 0 {
			at = r.hit + 1
		}
		parts = append(parts, lang.T("\"%s\" %d of %d", r.query, at, n))
	}
	if r.anchor >= 0 {
		selected := max(r.anchor, r.cursor) - min(r.anchor, r.cursor) + 1
		parts = append(parts, lang.N(selected, "%d line selected", "%d lines selected", selected))
	}
	var legend []string
	for _, id := range []string{"view.search", "view.prompt.prev", "view.select", "view.copy", "view.leave"} {
		if k := r.keys.Display(id); k != "" {
			a, _ := r.keys.Action(id)
			legend = append(legend, k+" "+a.LabelText())
		}
	}
	// The band's words start at space.Lead, and its legend ends at the blank that ends the band, a column gap after the words at least. A
	// band too narrow for all of it leaves out the legend first, then the words from the last part back, so the words never reach the
	// band's end blank
	edge := strings.Repeat(" ", bandEdge)
	room := w - space.Lead - bandEdge
	for len(parts) > 0 && ansi.StringWidth(strings.Join(parts, " · ")) > room {
		parts = parts[:len(parts)-1]
	}
	left := base.Render(strings.Repeat(" ", space.Lead))
	if len(parts) > 0 {
		left += base.Foreground(t.Over(t.Steel, t.Accent)).Bold(true).Render(parts[0])
	}
	if len(parts) > 1 {
		left += base.Foreground(t.Over(t.Steel, t.Text)).Render(" · " + strings.Join(parts[1:], " · "))
	}
	right := base.Foreground(t.Over(t.Steel, t.TextDim)).Render(strings.Join(legend, " · ") + edge)
	if ansi.StringWidth(left)+render.ColumnGap+ansi.StringWidth(right) > w {
		right = base.Render(edge)
	}
	pad := max(w-ansi.StringWidth(left)-ansi.StringWidth(right), 0)
	return left + base.Render(strings.Repeat(" ", pad)) + right, -1
}

// Hints returns the buttons while reading, and none while a search is typed.
func (r *Reader) Hints() []wm.Hint {
	if r.typing != nil {
		return nil
	}
	return []wm.Hint{{Action: "view.copy"}, {Action: "view.select"}, {Action: "view.search"}, {Action: "view.leave"}}
}

// Cursor returns the cursor's row.
func (r *Reader) Cursor() int { return r.cursor }
