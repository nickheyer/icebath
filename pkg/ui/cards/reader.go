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

// Text a reader moves through: its rows as plain text, the window of rows on screen and where its prompts and blocks lie
type Readable interface {
	// Rows of the text
	ReadRows() int
	// Plain text of a row
	ReadRow(i int) string
	// First row in view and how many rows show
	ReadWindow() (top, height int)
	// Scrolls so that the row is the first in view
	ReadScroll(top int)
	// Row of the prompt nearest before the row for a negative step or after it for a positive one, false when there is none that way
	ReadPrompt(from, d int) (int, bool)
	// Rows from and up to of the message or command output that holds the row
	ReadBlock(row int) (int, int)
}

// Text a search reads away from the UI loop, such as a long scrollback: the count of its rows and a reading of one row, both taken on the
// UI loop, the reading safe to call from another goroutine. The text is a card of the window manager, which the matches are addressed to
type Searchable interface {
	wm.Card
	ReadAll() (rows int, row func(i int) string)
}

// Matches a search of a Searchable text found away from the UI loop, addressed to the card that is the text, which hands them to the
// Found of its reader on the UI loop
type ReaderFound struct {
	reader *Reader
	card   wm.Card
	search int
	hits   []readHit
}

func (m ReaderFound) Addressee() wm.Card { return m.card }

// Match of a search in one row, its cell columns from and up to
type readHit struct {
	row, from, to int
}

// Reading mode over a text: a cursor row moved with the reading keys, prompts to jump between, a search with its matches, a selection of rows and
// copying. The same for a transcript, a terminal's scrollback and a long text
type Reader struct {
	src  Readable
	keys *keys.Map
	on   bool
	// Row the cursor is on
	cursor int
	// Row a selection started at, minus one while nothing is selected
	anchor int
	// Query being typed, nil while no search is typed
	typing *field.Field
	// Whether the search typed or last run goes upward
	back  bool
	query string
	// Matches in the order of their rows
	hits []readHit
	// Match the cursor last moved to
	hit int
	// Count of the searches run, which tells the matches of the last from those of one before it, and whether its matches are awaited
	search  int
	finding bool
}

// Reader over a text, not reading yet
func NewReader(src Readable, km *keys.Map) *Reader {
	return &Reader{src: src, keys: km, anchor: -1}
}

// Whether the reader holds the keys
func (r *Reader) Active() bool { return r.on }

// Whether a search query is being typed
func (r *Reader) Typing() bool { return r.typing != nil }

// Starts reading at the last row in view, with a search being typed when asked
func (r *Reader) Start(find bool) {
	top, height := r.src.ReadWindow()
	r.on, r.anchor, r.hit = true, -1, -1
	r.cursor = min(max(top+height-1, 0), max(r.src.ReadRows()-1, 0))
	r.typing = nil
	if find {
		r.typing, r.back = field.New(""), true
	}
}

// Stops reading, the search and selection dropped
func (r *Reader) Stop() {
	r.on, r.typing, r.anchor, r.query, r.hits = false, nil, -1, "", nil
	r.search, r.finding = r.search+1, false
}

// Keymap contexts while reading: the search bar and the field keys while a query is typed, otherwise the reading keys
func (r *Reader) Contexts() []string {
	if r.typing != nil {
		return []string{keys.Search, keys.Text}
	}
	return []string{keys.View}
}

// Keeps the cursor row in view, scrolling the least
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

// Moves the cursor by n rows
func (r *Reader) move(n int) {
	r.cursor += n
	r.reveal()
}

// Takes typed or pasted text into the query being typed, reporting whether the reader used it
func (r *Reader) Take(msg tea.Msg) bool {
	if r.typing == nil {
		return r.on
	}
	r.typing.Take(msg)
	return true
}

// Carries out a reading key, reporting whether the reader took it. The open key is left to the text's owner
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

// Finds every match of the query in the text, case folded, the cursor going to the first in the direction of the search: a text that can
// be read away from the UI loop is searched there, the command carrying its matches back, and any other here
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

// Takes the matches a search found away from the UI loop, unless reading stopped or another search began since, the cursor going to the
// first of them unless a new query is being typed
func (r *Reader) Found(msg ReaderFound) {
	if msg.reader != r || msg.search != r.search || !r.finding {
		return
	}
	r.hits, r.finding = msg.hits, false
	if r.typing == nil {
		r.step(1)
	}
}

// Matches of the lower case query in the rows, case folded, in the order of their rows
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

// Matches on the row, from the first up to one past the last, found by halving as the matches run in the order of their rows
func (r *Reader) onRow(row int) (int, int) {
	from, _ := slices.BinarySearchFunc(r.hits, row, func(h readHit, row int) int { return cmp.Compare(h.row, row) })
	to := from
	for to < len(r.hits) && r.hits[to].row == row {
		to++
	}
	return from, to
}

// Moves to the next match in the direction of the search, or against it for a negative step, wrapping around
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

// Copies the selected rows, otherwise the message or command output under the cursor, with a note of how much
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

// Whether the row lies in the selection
func (r *Reader) selected(row int) bool {
	return r.anchor >= 0 && row >= min(r.anchor, r.cursor) && row <= max(r.anchor, r.cursor)
}

// One rendered row of the window with the reading marks over it: the cursor and selection in its first cell and the matches lit, its colors kept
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
	return mark + ansi.Cut(line, 1, max(ansi.StringWidth(line), 1))
}

// Puts the reading marks onto the cells of a painted window whose first row is the text row top: the matches lit and the cursor and selection rows
// tinted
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

// Column of the caret of the query on the line at width w while one is typed, -1 while none is, told without painting the line
func (r *Reader) Caret(w int) int {
	if r.typing == nil {
		return -1
	}
	_, caret := r.typing.Line(max(w-space.Lead-1, 1))
	return space.Lead + caret
}

// Line naming the mode with the place of the cursor, the search and the keys that matter, the query with its caret while one is typed
func (r *Reader) Line(w int, t theme.Theme) (string, int) {
	base := lipgloss.NewStyle().Background(t.Steel)
	if r.typing != nil {
		lead := "/"
		if r.back {
			lead = "?"
		}
		// The search direction mark sits in the mark column, and the query starts at space.Lead
		text, caret := r.typing.Line(max(w-space.Lead-1, 1))
		line := base.Foreground(t.Over(t.Steel, t.Accent)).Bold(true).Render(lead+strings.Repeat(" ", space.Lead-ansi.StringWidth(lead))) +
			base.Foreground(t.Over(t.Steel, t.Text)).Render(text)
		return render.Fit(line+base.Render(strings.Repeat(" ", max(w-ansi.StringWidth(line), 0))), w, t), space.Lead + caret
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
	// The band's words start at space.Lead, and its legend ends the blank short of the band's end that mirrors the blank before the words
	edge := strings.Repeat(" ", space.Lead-space.Mark)
	left := base.Render(strings.Repeat(" ", space.Lead)) + base.Foreground(t.Over(t.Steel, t.Accent)).Bold(true).Render(parts[0]) +
		base.Foreground(t.Over(t.Steel, t.Text)).Render(" · "+strings.Join(parts[1:], " · "))
	right := base.Foreground(t.Over(t.Steel, t.TextDim)).Render(strings.Join(legend, " · ") + edge)
	if ansi.StringWidth(left)+ansi.StringWidth(right)+1 > w {
		right = ""
	}
	pad := max(w-ansi.StringWidth(left)-ansi.StringWidth(right), 0)
	return render.Fit(left+base.Render(strings.Repeat(" ", pad))+right, w, t), -1
}

// Buttons while reading, none while a search is typed
func (r *Reader) Hints() []wm.Hint {
	if r.typing != nil {
		return nil
	}
	return []wm.Hint{{Action: "view.copy"}, {Action: "view.select"}, {Action: "view.search"}, {Action: "view.leave"}}
}

// Row the cursor is on
func (r *Reader) Cursor() int { return r.cursor }
