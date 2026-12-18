package cards

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Readable exposes plain-text lines, viewport scrolling, prompt locations, and message blocks for Reader.
type Readable interface {
	// ReadRows returns the total number of lines.
	ReadRows() int
	// ReadRow returns the plain text of row i.
	ReadRow(i int) string
	// ReadWindow returns the first visible row and visible row count.
	ReadWindow() (top, height int)
	// ReadScroll scrolls so that top is the first visible row.
	ReadScroll(top int)
	// ReadPrompt returns the nearest prompt row in direction d (-1 or +1), or false if none exists.
	ReadPrompt(from, d int) (int, bool)
	// ReadBlock returns the [start, end) row range of the message or output block containing row.
	ReadBlock(row int) (int, int)
}

// Searchable supports asynchronous background search over large content via a lazy snapshot reader.
type Searchable interface {
	wm.Card
	ReadAll() func() []string
}

// ReaderFound delivers background search matches back to a Searchable card on the UI loop.
type ReaderFound struct {
	reader *Reader
	card   wm.Card
	search int
	hits   []readHit
}

func (m ReaderFound) Addressee() wm.Card { return m.card }

// readHit identifies a search match span [from, to) in row.
type readHit struct {
	row, from, to int
}

// Reader implements keyboard navigation, prompt jumping, search, selection, and copying over a Readable view.
type Reader struct {
	src  Readable
	keys *keys.Map
	on   bool
	// cursor is the active line index.
	cursor int
	// anchor is the selection start row, or -1 when nothing is selected.
	anchor int
	// typing stores the active search query field, or nil when not typing.
	typing *field.Field
	// back reports whether the current search searches upward.
	back  bool
	query string
	// hits stores search matches in row order.
	hits []readHit
	// hit is the index of the currently focused match.
	hit int
	// search increments per search to discard stale async results; finding reports a pending search.
	search  int
	finding bool
}

// NewReader creates an inactive Reader over src.
func NewReader(src Readable, km *keys.Map) *Reader {
	return &Reader{src: src, keys: km, anchor: -1}
}

// Active reports whether read mode is active.
func (r *Reader) Active() bool { return r.on }

// Typing reports whether a search query is currently being typed.
func (r *Reader) Typing() bool { return r.typing != nil }

// Start enters read mode at the last visible row, optionally starting a backward search.
func (r *Reader) Start(find bool) {
	top, height := r.src.ReadWindow()
	r.on, r.anchor, r.hit = true, -1, -1
	r.cursor = min(max(top+height-1, 0), max(r.src.ReadRows()-1, 0))
	r.typing = nil
	if find {
		r.typing, r.back = field.New(""), true
	}
}

// Stop exits read mode and clears search and selection state.
func (r *Reader) Stop() {
	r.on, r.typing, r.anchor, r.query, r.hits = false, nil, -1, "", nil
	r.search, r.finding = r.search+1, false
}

// Contexts returns active keymap contexts for search input or read navigation.
func (r *Reader) Contexts() []string {
	if r.typing != nil {
		return []string{keys.Search, keys.Text}
	}
	return []string{keys.View}
}

// reveal scrolls the viewport minimally to keep the cursor row visible.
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

// move shifts the cursor by n rows and scrolls it into view.
func (r *Reader) move(n int) {
	r.cursor += n
	r.reveal()
}

// Take forwards typed or pasted input to the active search field.
func (r *Reader) Take(msg tea.Msg) bool {
	if r.typing == nil {
		return r.on
	}
	r.typing.Take(msg)
	return true
}

// Action handles a read-mode keymap action and reports whether it was consumed.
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

// find computes case-insensitive search matches synchronously or asynchronously for Searchable sources.
func (r *Reader) find() tea.Cmd {
	r.hits, r.hit = nil, -1
	r.search, r.finding = r.search+1, false
	q := r.query
	if q == "" {
		return nil
	}
	if s, ok := r.src.(Searchable); ok {
		snap := s.ReadAll()
		if snap == nil {
			return nil
		}
		search := r.search
		r.finding = true
		return func() tea.Msg {
			lines := snap()
			return ReaderFound{reader: r, card: s, search: search, hits: matches(q, len(lines), func(i int) string { return lines[i] })}
		}
	}
	r.hits = matches(q, r.src.ReadRows(), r.src.ReadRow)
	r.step(1)
	return nil
}

// Found applies asynchronous search results if they match the active search.
func (r *Reader) Found(msg ReaderFound) {
	if msg.reader != r || msg.search != r.search || !r.finding {
		return
	}
	r.hits, r.finding = msg.hits, false
	if r.typing == nil {
		r.step(1)
	}
}

// sameRuneFold reports whether runes a and b match under Unicode simple case folding.
func sameRuneFold(a, b rune) bool {
	if a == b {
		return true
	}
	if a < b {
		a, b = b, a
	}
	if a < 0x80 {
		return 'a' <= a && a <= 'z' && a-('a'-'A') == b
	}
	for f := unicode.SimpleFold(b); f != b; f = unicode.SimpleFold(f) {
		if f == a {
			return true
		}
	}
	return false
}

// matches returns all case-insensitive occurrences of q across ANSI-stripped rows in row order.
func matches(q string, rows int, row func(i int) string) []readHit {
	qRunes := []rune(q)
	k := len(qRunes)
	if k == 0 {
		return nil
	}
	var hits []readHit
	var plainRunes []rune
	var offsets []int
	for i := range rows {
		plain := term.StripANSI(row(i))
		if len(plain) == 0 {
			continue
		}
		plainRunes = plainRunes[:0]
		offsets = offsets[:0]
		for off, r := range plain {
			plainRunes = append(plainRunes, r)
			offsets = append(offsets, off)
		}
		if len(plainRunes) < k {
			continue
		}
		offsets = append(offsets, len(plain))
		for pos := 0; pos+k <= len(plainRunes); {
			matched := true
			for j := range k {
				if !sameRuneFold(plainRunes[pos+j], qRunes[j]) {
					matched = false
					break
				}
			}
			if !matched {
				pos++
				continue
			}
			startByte, endByte := offsets[pos], offsets[pos+k]
			from := ansi.StringWidth(plain[:startByte])
			to := from + ansi.StringWidth(plain[startByte:endByte])
			hits = append(hits, readHit{row: i, from: from, to: to})
			pos += k
		}
	}
	return hits
}

// onRow returns the [from, to) slice indices of matches falling on row.
func (r *Reader) onRow(row int) (int, int) {
	from, _ := slices.BinarySearchFunc(r.hits, row, func(h readHit, row int) int { return cmp.Compare(h.row, row) })
	to := from
	for to < len(r.hits) && r.hits[to].row == row {
		to++
	}
	return from, to
}

// step advances to the next or previous search match in the search direction, wrapping around.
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

// copy copies the selected rows or current block to the clipboard and notifies the line count.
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

// CopySelection copies selected rows in read mode, returning false if no selection is active.
func (r *Reader) CopySelection() (tea.Cmd, bool) {
	if !r.on || r.anchor < 0 {
		return nil, false
	}
	return r.copy(), true
}

// selected reports whether row falls within the active line selection.
func (r *Reader) selected(row int) bool {
	return r.anchor >= 0 && row >= min(r.anchor, r.cursor) && row <= max(r.anchor, r.cursor)
}

// Mark overlays cursor, selection, and search match highlights onto a rendered row.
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
		// Split around each match to apply highlight styling without losing surrounding ANSI colors.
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
	// Replace the leading blank column with the cursor or selection marker.
	return mark + ansi.Cut(line, space.Mark, max(ansi.StringWidth(line), space.Mark))
}

// MarkBuffer overlays search matches and cursor/selection row tints onto a cell buffer.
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
		// Terminal rows have no leading margin, so tint the full row instead.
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

// bandEdge is the trailing margin at the right of the status band, matching the leading text offset.
const bandEdge = space.Lead - space.Mark

// Caret returns the query cursor column on the status band at width w, or -1 if unavailable.
func (r *Reader) Caret(w int) int {
	if r.typing == nil || w <= space.Lead+bandEdge {
		return -1
	}
	_, caret := r.typing.Line(w - space.Lead - bandEdge)
	return space.Lead + caret
}

// Line renders the w-column read-mode status band with cursor position, search status, selection count, and key hints.
func (r *Reader) Line(w int, t theme.Theme) (string, int) {
	base := lipgloss.NewStyle().Background(t.Steel)
	if w <= space.Lead+bandEdge {
		// Leave the band empty if width is too narrow for text between margins.
		return base.Render(strings.Repeat(" ", max(w, 0))), -1
	}
	if r.typing != nil {
		lead := "/"
		if r.back {
			lead = "?"
		}
		// Place the search direction prefix in the mark column and the query at space.Lead.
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
	// Drop the shortcut legend first, then trailing status parts, if the band is too narrow.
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

// Hints returns action hints for read mode, or nil while typing a search.
func (r *Reader) Hints() []wm.Hint {
	if r.typing != nil {
		return nil
	}
	return []wm.Hint{{Action: "view.copy"}, {Action: "view.select"}, {Action: "view.search"}, {Action: "view.leave"}}
}

// Cursor returns the active cursor row index.
func (r *Reader) Cursor() int { return r.cursor }
