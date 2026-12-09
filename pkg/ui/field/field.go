// Package field is the line editor behind every text field in the toolkit. The text context's keymap actions drive it, the same actions
// that the prompt answers.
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

// undoLimit is the maximum number of edits on a field's undo trail.
const undoLimit = 100

// undoRunes is the maximum number of runes on a field's undo trail over all its edits, so a long text edited many times keeps a few
// copies at most.
const undoRunes = 1 << 20

// state is a text and a caret that an undo or a redo restores.
type state struct {
	value  []rune
	cursor int
}

// Field is editable text with a caret, the text context's readline keys, undo and redo.
type Field struct {
	value  []rune
	cursor int
	undo   []state
	redo   []state
	// whole reports whether the full text shows selected, so the next typing replaces it
	whole bool
	// pasting reports whether the paste key requested the clipboard and its answer is awaited
	pasting bool
	// Multiline reports whether a typed or pasted line break stays a line break, and whether the newline action breaks the line
	Multiline bool
	// Masked reports whether the text shows as dots
	Masked bool
	// rev is the text's revision, which moves with every change. text and shot are the text as a string and as one row, kept for the
	// revision at which they were made
	rev  uint64
	text string
	said uint64
	told bool
	shot row
}

// row is the text's single row as last made for a caret and a width.
type row struct {
	ok     bool
	rev    uint64
	cursor int
	width  int
	masked bool
	text   string
	caret  int
}

// New returns a field with the text and the caret at its end.
func New(text string) *Field {
	f := &Field{}
	f.value = f.clean(text)
	f.cursor = len(f.value)
	return f
}

// Value returns the text typed so far.
func (f *Field) Value() string {
	if !f.told || f.said != f.rev {
		f.text, f.said, f.told = string(f.value), f.rev, true
	}
	return f.text
}

// Empty reports whether the field has no text.
func (f *Field) Empty() bool { return len(f.value) == 0 }

// Cursor returns the caret as a rune offset into the text.
func (f *Field) Cursor() int { return f.cursor }

// Whole reports whether the full text shows selected, so typing replaces it.
func (f *Field) Whole() bool { return f.whole && len(f.value) > 0 }

// SelectAll selects the full text, so the next typing replaces it and the next move or delete drops the selection.
func (f *Field) SelectAll() { f.whole = true }

// SetValue replaces the text and puts the caret at its end. The replaced text goes on the undo trail.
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

// SetCursor moves the caret to a rune offset into the text.
func (f *Field) SetCursor(at int) { f.cursor = min(max(at, 0), len(f.value)) }

// clean returns the text a field holds for text that was typed, pasted or read from a store: without escape sequences and control
// characters, without bidirectional controls and Unicode TAG characters, which show one text while the field holds another, with a
// carriage return as a line break, with tabs as spaces, and with line breaks folded into spaces unless the field is multiline. An escape
// sequence goes whole, so a pasted color leaves none of its characters behind, and a valid emoji tag sequence stays.
func (f *Field) clean(text string) []rune {
	text = term.StripToolMetadata(term.SanitizeDisplay(text))
	if !f.Multiline {
		text = strings.ReplaceAll(strings.TrimRight(text, "\n"), "\n", " ")
	}
	return []rune(strings.ReplaceAll(text, "\t", "    "))
}

// record saves the text before an edit on the undo trail and drops the redo trail.
func (f *Field) record() {
	f.undo = kept(append(f.undo, state{value: slices.Clone(f.value), cursor: f.cursor}))
	f.redo = nil
}

// kept returns a trail's newest edits within its edit and rune limits, always with the newest edit. The dropped edits are cleared, so
// their text is freed.
func kept(trail []state) []state {
	from, runes := len(trail)-1, len(trail[len(trail)-1].value)
	for from > 0 && len(trail)-from < undoLimit && runes+len(trail[from-1].value) <= undoRunes {
		from--
		runes += len(trail[from].value)
	}
	clear(trail[:from])
	return trail[from:]
}

// Insert inserts text at the caret as typed, replacing a selected full text, and reports whether anything was inserted.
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

// Take takes typed text, a paste, or the clipboard answer that the paste key requested, and reports whether the text changed.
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

// line returns the offsets where the caret's line starts and ends.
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

// wordLeft returns the offset where the word before the caret starts.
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

// wordRight returns the offset where the word after the caret ends.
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

// cut removes the text between two offsets, leaves the caret at the first offset, and reports whether anything was removed.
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

// swap steps back or forward one edit and saves the text it leaves on the other trail.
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

// Action runs a text context action and reports whether the field answers it, with the command that the action needs, such as a
// clipboard read.
func (f *Field) Action(id string) (tea.Cmd, bool) {
	if !strings.HasPrefix(id, "text.") {
		return nil, false
	}
	f.cursor = min(max(f.cursor, 0), len(f.value))
	whole := f.Whole()
	f.whole = false
	start, end := f.line()
	switch id {
	case "text.left":
		f.cursor = max(f.cursor-1, 0)
		if whole {
			f.cursor = 0
		}
	case "text.right":
		f.cursor = min(f.cursor+1, len(f.value))
	case "text.word.left":
		f.cursor = f.wordLeft()
	case "text.word.right":
		f.cursor = f.wordRight()
	case "text.line.start":
		f.cursor = start
	case "text.line.end":
		f.cursor = end
	case "text.delete.back":
		switch {
		case whole:
			f.cut(0, len(f.value))
		case f.cursor > 0:
			f.cut(f.cursor-1, f.cursor)
		}
	case "text.delete.forward":
		switch {
		case whole:
			f.cut(0, len(f.value))
		case f.cursor < len(f.value):
			f.cut(f.cursor, f.cursor+1)
		}
	case "text.delete.word.back":
		f.cut(f.wordLeft(), f.cursor)
	case "text.delete.word.forward":
		f.cut(f.cursor, f.wordRight())
	case "text.delete.line.before":
		f.cut(start, f.cursor)
	case "text.delete.line.after":
		f.cut(f.cursor, end)
	case "text.undo":
		f.swap(&f.undo, &f.redo)
	case "text.redo":
		f.swap(&f.redo, &f.undo)
	case "text.newline":
		if !f.Multiline {
			return nil, false
		}
		f.record()
		f.value = slices.Insert(f.value, f.cursor, '\n')
		f.cursor++
		f.rev++
	case "text.select.all":
		f.whole = true
	case "text.copy":
		if !whole || f.Masked {
			return nil, false
		}
		f.whole = true
		return clip.Copy(f.Value()), true
	case "text.paste":
		f.pasting = true
		return tea.ReadClipboard, true
	default:
		return nil, false
	}
	return nil, true
}

// Vertical moves the caret a line up or down and keeps its column. It returns false when the text has no line in that direction.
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

// cell returns the cell that a rune shows as, and a dot while the field is masked.
func (f *Field) cell(r rune) string {
	if f.Masked {
		return "•"
	}
	return string(r)
}

// Line returns the text as a single row in width cells, scrolled to keep the caret visible, and the caret's column in the row. The row
// starts at the first cell from which the text up to the caret is narrower than the width. That text only narrows as cells leave its left,
// so the cell is found by halving, and the row is made once for each text, caret and width.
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
	// The row is the field's view, which scrolls sideways with the caret: it splits the text at the view's right edge, and moving the caret
	// brings every character into view, so the text is never cut
	text, caret := ansi.Truncate(shown[at[lo]:], width, ""), wide(lo)
	f.shot = row{ok: true, rev: f.rev, cursor: cursor, width: width, masked: f.Masked, text: text, caret: caret}
	return text, caret
}

// Wrapped returns the text as rows of at most room cells, broken at line breaks and wrapped, with the caret's column and row. Each
// character is measured with the marks that join it, the way the terminal draws it, so a row never runs past room cells while room holds
// a wide character. A caret inside a joined character sits before it.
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
