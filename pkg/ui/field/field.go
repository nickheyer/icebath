// Package field implements the single- and multi-line text editor used across UI inputs.
package field

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
)

// undoLimit caps the number of edits retained in the undo stack.
const undoLimit = 100

// undoRunes caps total rune count across all retained undo states.
const undoRunes = 1 << 20

// state holds a text snapshot and cursor offset for undo/redo.
type state struct {
	value  []rune
	cursor int
}

// Field is an editable text buffer with readline navigation, undo/redo, and paste support.
type Field struct {
	value  []rune
	cursor int
	undo   []state
	redo   []state
	// whole indicates whether the entire buffer is selected so the next input replaces it.
	whole bool
	// pasting tracks an in-flight clipboard read waiting for tea.ClipboardMsg.
	pasting bool
	// Multiline preserves newlines on insert/paste and allows text.newline.
	Multiline bool
	// Masked renders characters as bullets.
	Masked bool
	// rev increments on every buffer change; text and shot cache derived string and single-line renders.
	rev  uint64
	text string
	said uint64
	told bool
	shot row
}

// row caches the rendered single-line output for a given revision, cursor, and width.
type row struct {
	ok     bool
	rev    uint64
	cursor int
	width  int
	masked bool
	text   string
	caret  int
}

// New creates a Field initialized with text and the cursor at the end.
func New(text string) *Field {
	f := &Field{}
	f.value = f.clean(text)
	f.cursor = len(f.value)
	return f
}

// Value returns the current text.
func (f *Field) Value() string {
	if !f.told || f.said != f.rev {
		f.text, f.said, f.told = string(f.value), f.rev, true
	}
	return f.text
}

// Empty reports whether the buffer is empty.
func (f *Field) Empty() bool { return len(f.value) == 0 }

// Cursor returns the cursor position as a rune offset.
func (f *Field) Cursor() int { return f.cursor }

// Whole reports whether the entire non-empty buffer is selected.
func (f *Field) Whole() bool { return f.whole && len(f.value) > 0 }

// SelectAll selects the entire buffer so the next input replaces it.
func (f *Field) SelectAll() { f.whole = true }

// SetValue replaces the text and moves the cursor to the end, recording an undo entry.
func (f *Field) SetValue(text string) {
	next := f.clean(text)
	if slices.Equal(next, f.value) {
		f.cursor = len(f.value)
		return
	}
	f.record()
	f.value, f.cursor, f.whole = next, len(next), false
	f.rev++
}

// SetCursor moves the cursor to a clamped rune offset.
func (f *Field) SetCursor(at int) { f.cursor = min(max(at, 0), len(f.value)) }

// clean strips escape sequences, control characters, bidi controls, and Unicode TAGs, folding tabs to spaces and newlines to spaces unless Multiline.
func (f *Field) clean(text string) []rune {
	text = term.StripToolMetadata(term.SanitizeDisplay(text))
	if !f.Multiline {
		text = strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", " ")
	}
	return []rune(strings.ReplaceAll(text, "\t", "    "))
}

// record pushes the current state onto the undo stack and clears redo.
func (f *Field) record() {
	f.undo = kept(append(f.undo, state{value: slices.Clone(f.value), cursor: f.cursor}))
	f.redo = nil
}

// kept trims trail to stay within undoLimit and undoRunes, zeroing evicted entries.
func kept(trail []state) []state {
	from, runes := len(trail)-1, len(trail[len(trail)-1].value)
	for from > 0 && len(trail)-from < undoLimit && runes+len(trail[from-1].value) <= undoRunes {
		from--
		runes += len(trail[from].value)
	}
	clear(trail[:from])
	return trail[from:]
}

// Insert inserts cleaned text at the cursor (replacing any SelectAll selection) and reports whether the buffer changed.
func (f *Field) Insert(text string) bool {
	runes := f.clean(text)
	if len(runes) == 0 {
		return false
	}
	f.record()
	if f.Whole() {
		f.value, f.cursor = nil, 0
	}
	f.whole = false
	f.cursor = min(max(f.cursor, 0), len(f.value))
	f.value = slices.Insert(f.value, f.cursor, runes...)
	f.cursor += len(runes)
	f.rev++
	return true
}

// Take handles typed keys, paste events, and requested clipboard responses, reporting whether the buffer changed.
func (f *Field) Take(msg tea.Msg) bool {
	switch m := msg.(type) {
	case tea.KeyPressMsg:
		return m.Text != "" && f.Insert(m.Text)
	case tea.PasteMsg:
		return f.Insert(m.Content)
	case tea.ClipboardMsg:
		if !f.pasting {
			return false
		}
		f.pasting = false
		return f.Insert(m.Content)
	}
	return false
}

// line returns the start and end rune offsets of the cursor's line.
func (f *Field) line() (int, int) {
	start, end := f.cursor, f.cursor
	for start > 0 && f.value[start-1] != '\n' {
		start--
	}
	for end < len(f.value) && f.value[end] != '\n' {
		end++
	}
	return start, end
}

// wordLeft returns the start rune offset of the word before the cursor.
func (f *Field) wordLeft() int {
	i := f.cursor
	for i > 0 && unicode.IsSpace(f.value[i-1]) {
		i--
	}
	for i > 0 && !unicode.IsSpace(f.value[i-1]) {
		i--
	}
	return i
}

// wordRight returns the end rune offset of the word after the cursor.
func (f *Field) wordRight() int {
	i := f.cursor
	for i < len(f.value) && unicode.IsSpace(f.value[i]) {
		i++
	}
	for i < len(f.value) && !unicode.IsSpace(f.value[i]) {
		i++
	}
	return i
}

// cut deletes runes in [from, to), moves the cursor to from, and reports whether anything changed.
func (f *Field) cut(from, to int) bool {
	if from >= to {
		return false
	}
	f.record()
	f.value = slices.Delete(f.value, from, to)
	f.cursor = from
	f.rev++
	return true
}

// swap pops from and pushes the current state onto to for undo or redo.
func (f *Field) swap(from, to *[]state) bool {
	n := len(*from)
	if n == 0 {
		return false
	}
	s := (*from)[n-1]
	*from = (*from)[:n-1]
	*to = append(*to, state{value: slices.Clone(f.value), cursor: f.cursor})
	f.value, f.cursor = s.value, min(s.cursor, len(s.value))
	f.rev++
	return true
}

// Action executes a text context action and reports whether it was handled, returning any async command (e.g. clipboard read).
func (f *Field) Action(id string) (tea.Cmd, bool) {
	if !strings.HasPrefix(id, "text.") {
		return nil, false
	}
	f.cursor = min(max(f.cursor, 0), len(f.value))
	whole := f.Whole()
	start, end := f.line()
	switch id {
	case "text.left":
		f.whole = false
		if whole {
			f.cursor = 0
		} else {
			f.cursor = max(f.cursor-1, 0)
		}
	case "text.right":
		f.whole = false
		if whole {
			f.cursor = len(f.value)
		} else {
			f.cursor = min(f.cursor+1, len(f.value))
		}
	case "text.word.left":
		f.whole = false
		f.cursor = f.wordLeft()
	case "text.word.right":
		f.whole = false
		f.cursor = f.wordRight()
	case "text.line.start":
		f.whole = false
		f.cursor = start
	case "text.line.end":
		f.whole = false
		f.cursor = end
	case "text.delete.back":
		f.whole = false
		switch {
		case whole:
			f.cut(0, len(f.value))
		case f.cursor > 0:
			f.cut(f.cursor-1, f.cursor)
		}
	case "text.delete.forward":
		f.whole = false
		switch {
		case whole:
			f.cut(0, len(f.value))
		case f.cursor < len(f.value):
			f.cut(f.cursor, f.cursor+1)
		}
	case "text.delete.word.back":
		f.whole = false
		f.cut(f.wordLeft(), f.cursor)
	case "text.delete.word.forward":
		f.whole = false
		f.cut(f.cursor, f.wordRight())
	case "text.delete.line.before":
		f.whole = false
		f.cut(start, f.cursor)
	case "text.delete.line.after":
		f.whole = false
		f.cut(f.cursor, end)
	case "text.undo":
		f.whole = false
		f.swap(&f.undo, &f.redo)
	case "text.redo":
		f.whole = false
		f.swap(&f.redo, &f.undo)
	case "text.newline":
		if !f.Multiline {
			return nil, false
		}
		f.whole = false
		f.record()
		if whole {
			f.value, f.cursor = []rune{'\n'}, 1
		} else {
			f.value = slices.Insert(f.value, f.cursor, '\n')
			f.cursor++
		}
		f.rev++
	case "text.select.all":
		f.whole = true
	case "text.copy":
		if !whole || f.Masked {
			return nil, false
		}
		return clip.Copy(f.Value()), true
	case "text.paste":
		f.pasting = true
		return tea.ReadClipboard, true
	default:
		return nil, false
	}
	return nil, true
}

// Vertical moves the cursor up or down one line preserving column, returning false at the boundary.
func (f *Field) Vertical(step int) bool {
	f.cursor = min(max(f.cursor, 0), len(f.value))
	start, end := f.line()
	column := f.cursor - start
	if step < 0 {
		if start == 0 {
			return false
		}
		f.cursor = start - 1
		above, _ := f.line()
		f.cursor = min(above+column, start-1)
		return true
	}
	if end == len(f.value) {
		return false
	}
	f.cursor = end + 1
	_, below := f.line()
	f.cursor = min(end+1+column, below)
	return true
}

// cell returns the display glyph for rune r (or a bullet when Masked).
func (f *Field) cell(r rune) string {
	if f.Masked {
		return "•"
	}
	return string(r)
}

// Line renders a single horizontally scrolled row fitting width cells and returns the rendered text and cursor column.
func (f *Field) Line(width int) (string, int) {
	if width <= 0 {
		return "", 0
	}
	cursor := min(f.cursor, len(f.value))
	if s := &f.shot; s.ok && s.rev == f.rev && s.cursor == cursor && s.width == width && s.masked == f.Masked {
		return s.text, s.caret
	}
	var all strings.Builder
	at := make([]int, len(f.value)+1)
	for i, r := range f.value {
		at[i] = all.Len()
		switch {
		case r == '\n':
			all.WriteString("⏎")
		default:
			all.WriteString(f.cell(r))
		}
	}
	at[len(f.value)] = all.Len()
	shown := all.String()
	wide := func(from int) int { return ansi.StringWidth(shown[at[from]:at[cursor]]) }
	lo, hi := 0, cursor
	for lo < hi {
		if mid := (lo + hi) / 2; wide(mid) >= width {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	// Truncate the horizontally scrolled slice to width cells.
	text, caret := ansi.Truncate(shown[at[lo]:], width, ""), wide(lo)
	f.shot = row{ok: true, rev: f.rev, cursor: cursor, width: width, masked: f.Masked, text: text, caret: caret}
	return text, caret
}

// Wrapped breaks and wraps text to at most room cells per line, returning the lines and the cursor column and row.
func (f *Field) Wrapped(room int) (lines []string, cx, cy int) {
	room = max(room, 1)
	var row strings.Builder
	column := 0
	flush := func() {
		lines = append(lines, row.String())
		row.Reset()
		column = 0
	}
	rest := string(f.value)
	for i := 0; rest != ""; {
		g, _ := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
		if g == "" {
			_, size := utf8.DecodeRuneInString(rest)
			g = rest[:size]
		}
		rest = rest[len(g):]
		n := utf8.RuneCountInString(g)
		caret := f.cursor >= i && f.cursor < i+n
		i += n
		if g == "\n" {
			if caret {
				cx, cy = column, len(lines)
			}
			flush()
			continue
		}
		cell := g
		if f.Masked {
			cell = "•"
		}
		w := ansi.StringWidth(cell)
		if column > 0 && column+w > room {
			flush()
		}
		if caret {
			cx, cy = column, len(lines)
		}
		row.WriteString(cell)
		column += w
	}
	if f.cursor >= len(f.value) {
		cx, cy = column, len(lines)
	}
	return append(lines, row.String()), cx, cy
}
