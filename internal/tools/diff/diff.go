// Package diff provides difflib-style sequence matching, unified diff generation, unified diff parsing, and the classification of a
// unified diff's lines.
package diff

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Match represents a contiguous run of Size equal elements at a[I:] and b[J:].
type Match struct{ I, J, Size int }

// Opcode describes a diff operation (equal, replace, delete, or insert) between a[I1:I2] and b[J1:J2].
type Opcode struct {
	Tag            string
	I1, I2, J1, J2 int
}

// Matcher computes matching blocks, opcodes, and similarity ratios between two sequences.
type Matcher[T comparable] struct {
	a, b    []T
	b2j     map[T][]int
	junk    map[T]bool
	blocks  []Match
	opcodes []Opcode
}

// New returns a Matcher comparing a and b, optionally ignoring junk elements and high-frequency elements when autojunk is true.
func New[T comparable](isjunk func(T) bool, a, b []T, autojunk bool) *Matcher[T] {
	m := &Matcher[T]{a: a, b: b, b2j: map[T][]int{}, junk: map[T]bool{}}
	for i, elt := range b {
		m.b2j[elt] = append(m.b2j[elt], i)
	}
	if isjunk != nil {
		for elt := range m.b2j {
			if isjunk(elt) {
				m.junk[elt] = true
				delete(m.b2j, elt)
			}
		}
	}
	if n := len(b); autojunk && n >= 200 {
		limit := n/100 + 1
		for elt, at := range m.b2j {
			if len(at) > limit {
				delete(m.b2j, elt)
			}
		}
	}
	return m
}

// Runes returns a Matcher over the Unicode runes of a and b.
func Runes(a, b string) *Matcher[rune] {
	return New[rune](nil, []rune(a), []rune(b), true)
}

// Ratio returns the similarity score between a and b in [0, 1].
func Ratio(a, b string) float64 {
	return Runes(a, b).Ratio()
}

func (m *Matcher[T]) longest(alo, ahi, blo, bhi int) Match {
	a, b := m.a, m.b
	besti, bestj, size := alo, blo, 0
	lengths := map[int]int{}
	for i := alo; i < ahi; i++ {
		next := map[int]int{}
		for _, j := range m.b2j[a[i]] {
			if j < blo {
				continue
			}
			if j >= bhi {
				break
			}
			k := lengths[j-1] + 1
			next[j] = k
			if k > size {
				besti, bestj, size = i-k+1, j-k+1, k
			}
		}
		lengths = next
	}
	for besti > alo && bestj > blo && !m.junk[b[bestj-1]] && a[besti-1] == b[bestj-1] {
		besti, bestj, size = besti-1, bestj-1, size+1
	}
	for besti+size < ahi && bestj+size < bhi && !m.junk[b[bestj+size]] && a[besti+size] == b[bestj+size] {
		size++
	}
	for besti > alo && bestj > blo && m.junk[b[bestj-1]] && a[besti-1] == b[bestj-1] {
		besti, bestj, size = besti-1, bestj-1, size+1
	}
	for besti+size < ahi && bestj+size < bhi && m.junk[b[bestj+size]] && a[besti+size] == b[bestj+size] {
		size++
	}
	return Match{besti, bestj, size}
}

// Blocks returns matching blocks in order, merging adjacent runs and ending with a zero-size sentinel.
func (m *Matcher[T]) Blocks() []Match {
	if m.blocks != nil {
		return m.blocks
	}
	queue := [][4]int{{0, len(m.a), 0, len(m.b)}}
	var found []Match
	for len(queue) > 0 {
		q := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		x := m.longest(q[0], q[1], q[2], q[3])
		if x.Size == 0 {
			continue
		}
		found = append(found, x)
		if q[0] < x.I && q[2] < x.J {
			queue = append(queue, [4]int{q[0], x.I, q[2], x.J})
		}
		if x.I+x.Size < q[1] && x.J+x.Size < q[3] {
			queue = append(queue, [4]int{x.I + x.Size, q[1], x.J + x.Size, q[3]})
		}
	}
	slices.SortFunc(found, func(p, q Match) int {
		if p.I != q.I {
			return p.I - q.I
		}
		if p.J != q.J {
			return p.J - q.J
		}
		return p.Size - q.Size
	})
	var joined []Match
	run := Match{}
	for _, block := range found {
		if run.I+run.Size == block.I && run.J+run.Size == block.J {
			run.Size += block.Size
			continue
		}
		if run.Size > 0 {
			joined = append(joined, run)
		}
		run = block
	}
	if run.Size > 0 {
		joined = append(joined, run)
	}
	m.blocks = append(joined, Match{len(m.a), len(m.b), 0})
	return m.blocks
}

// Opcodes returns the edit sequence transforming a into b.
func (m *Matcher[T]) Opcodes() []Opcode {
	if m.opcodes != nil {
		return m.opcodes
	}
	i, j := 0, 0
	codes := []Opcode{}
	for _, block := range m.Blocks() {
		tag := ""
		switch {
		case i < block.I && j < block.J:
			tag = "replace"
		case i < block.I:
			tag = "delete"
		case j < block.J:
			tag = "insert"
		}
		if tag != "" {
			codes = append(codes, Opcode{tag, i, block.I, j, block.J})
		}
		i, j = block.I+block.Size, block.J+block.Size
		if block.Size > 0 {
			codes = append(codes, Opcode{"equal", block.I, i, block.J, j})
		}
	}
	m.opcodes = codes
	return codes
}

// Grouped splits Opcodes into change hunks with up to n context elements around each edit.
func (m *Matcher[T]) Grouped(n int) [][]Opcode {
	codes := slices.Clone(m.Opcodes())
	if len(codes) == 0 {
		codes = []Opcode{{"equal", 0, 1, 0, 1}}
	}
	if c := codes[0]; c.Tag == "equal" {
		codes[0] = Opcode{c.Tag, max(c.I1, c.I2-n), c.I2, max(c.J1, c.J2-n), c.J2}
	}
	if last := len(codes) - 1; codes[last].Tag == "equal" {
		c := codes[last]
		codes[last] = Opcode{c.Tag, c.I1, min(c.I2, c.I1+n), c.J1, min(c.J2, c.J1+n)}
	}
	var groups [][]Opcode
	var group []Opcode
	for _, c := range codes {
		i1, j1 := c.I1, c.J1
		if c.Tag == "equal" && c.I2-c.I1 > 2*n {
			group = append(group, Opcode{c.Tag, i1, min(c.I2, i1+n), j1, min(c.J2, j1+n)})
			groups = append(groups, group)
			group = nil
			i1, j1 = max(i1, c.I2-n), max(j1, c.J2-n)
		}
		group = append(group, Opcode{c.Tag, i1, c.I2, j1, c.J2})
	}
	if len(group) > 0 && !(len(group) == 1 && group[0].Tag == "equal") {
		groups = append(groups, group)
	}
	return groups
}

// Ratio returns the sequence similarity score in [0, 1].
func (m *Matcher[T]) Ratio() float64 {
	matched := 0
	for _, block := range m.Blocks() {
		matched += block.Size
	}
	if total := len(m.a) + len(m.b); total > 0 {
		return 2 * float64(matched) / float64(total)
	}
	return 1
}

// span formats a unified diff hunk range (start,length) matching difflib conventions.
func span(start, stop int) string {
	first, length := start+1, stop-start
	switch length {
	case 1:
		return fmt.Sprint(first)
	case 0:
		first--
	}
	return fmt.Sprintf("%d,%d", first, length)
}

// NoNewline is the unified diff marker for a line lacking a trailing newline.
const NoNewline = `\ No newline at end of file`

// Ends reports whether line terminates with a line break character.
func Ends(line string) bool {
	switch r, _ := utf8.DecodeLastRuneInString(line); r {
	case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// Unified formats a unified diff between line slices a and b with n lines of context, returning empty if equal.
func Unified(a, b []string, from, to string, n int) string {
	var out strings.Builder
	put := func(sign, line string) {
		out.WriteString(sign)
		out.WriteString(line)
		if !Ends(line) {
			out.WriteByte('\n')
			out.WriteString(NoNewline)
			out.WriteByte('\n')
		}
	}
	for _, group := range New[string](nil, a, b, true).Grouped(n) {
		if out.Len() == 0 {
			fmt.Fprintf(&out, "--- %s\n+++ %s\n", from, to)
		}
		first, last := group[0], group[len(group)-1]
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", span(first.I1, last.I2), span(first.J1, last.J2))
		for _, c := range group {
			if c.Tag == "equal" {
				for _, line := range a[c.I1:c.I2] {
					put(" ", line)
				}
				continue
			}
			if c.Tag == "replace" || c.Tag == "delete" {
				for _, line := range a[c.I1:c.I2] {
					put("-", line)
				}
			}
			if c.Tag == "replace" || c.Tag == "insert" {
				for _, line := range b[c.J1:c.J2] {
					put("+", line)
				}
			}
		}
	}
	return out.String()
}

// Files returns a unified diff between before and after for the named file.
func Files(before, after, name string) string {
	return Unified(Lines(before), Lines(after), "a/"+name, "b/"+name, 3)
}

// Lines splits s into lines while preserving each line's trailing line break.
func Lines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		end := -1
		switch r {
		case '\n', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			end = i + size
		case '\r':
			end = i + 1
			if i+1 < len(s) && s[i+1] == '\n' {
				end = i + 2
			}
		}
		if end >= 0 {
			out = append(out, s[start:end])
			start, i = end, end
			continue
		}
		i += size
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// Split splits s into lines with trailing line breaks removed.
func Split(s string) []string {
	lines := Lines(s)
	for i, line := range lines {
		if strings.HasSuffix(line, "\r\n") {
			lines[i] = line[:len(line)-2]
			continue
		}
		switch r, size := utf8.DecodeLastRuneInString(line); r {
		case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', ' ', ' ':
			lines[i] = line[:len(line)-size]
		}
	}
	return lines
}

// File represents one file section in a parsed unified diff.
type File struct {
	// From and To are the header paths (or "/dev/null" for added/deleted files).
	From, To string
	Hunks    []Hunk
	// Notes holds non-hunk metadata lines associated with the file.
	Notes []string
}

// Hunk represents one changed region and its surrounding context in a File.
type Hunk struct {
	// Head is the raw hunk header line, or empty if headless.
	Head string
	// 1-based starting line numbers and line counts (0 when omitted by the header).
	OldStart, OldCount, NewStart, NewCount int
	// Lines holds the hunk lines prefixed by ' ', '-', or '+' with their original line breaks.
	Lines []string
}

// Texts reconstructs the before and after text covered by the hunk.
func (h Hunk) Texts() (before, after string) {
	var old, updated strings.Builder
	for _, line := range h.Lines {
		switch line[0] {
		case ' ':
			old.WriteString(line[1:])
			updated.WriteString(line[1:])
		case '-':
			old.WriteString(line[1:])
		case '+':
			updated.WriteString(line[1:])
		}
	}
	return old.String(), updated.String()
}

// Name returns the file path without its a/ or b/ prefix.
func (f File) Name() string {
	if f.To != "" && f.To != "/dev/null" {
		return strings.TrimPrefix(f.To, "b/")
	}
	if f.From != "/dev/null" {
		return strings.TrimPrefix(f.From, "a/")
	}
	return ""
}

// head parses line numbers and counts from a @@ hunk header.
func head(line string) (h Hunk, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 3 || fields[0] != "@@" || !strings.HasPrefix(fields[1], "-") || !strings.HasPrefix(fields[2], "+") {
		return h, false
	}
	read := func(text string) (start, count int, ok bool) {
		first, length, counted := strings.Cut(text[1:], ",")
		count = 1
		var err error
		if start, err = strconv.Atoi(first); err != nil || start < 0 {
			return 0, 0, false
		}
		if counted {
			if count, err = strconv.Atoi(length); err != nil || count < 0 {
				return 0, 0, false
			}
		}
		// A zero-count range refers to the preceding line.
		if count == 0 {
			start++
		}
		return start, count, true
	}
	var oldOK, newOK bool
	h.OldStart, h.OldCount, oldOK = read(fields[1])
	h.NewStart, h.NewCount, newOK = read(fields[2])
	h.Head = line
	return h, oldOK && newOK
}

// Parse parses unified diff text into File structs, using hunk line counts so removed lines starting with "--" are not misread as headers.
func Parse(text string) []File {
	var files []File
	var file *File
	var hunk *Hunk
	// Remaining expected old/new line counts in the active hunk (unused for headless hunks).
	old, updated, counted := 0, 0, false
	closeHunk := func() {
		if file != nil && hunk != nil && len(hunk.Lines) > 0 {
			file.Hunks = append(file.Hunks, *hunk)
		}
		hunk, old, updated, counted = nil, 0, 0, false
	}
	closeFile := func() {
		closeHunk()
		if file != nil {
			files = append(files, *file)
		}
		file = nil
	}
	lines := Lines(text)
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		bare := strings.TrimRight(line, "\r\n")
		inside := hunk != nil && (!counted || old > 0 || updated > 0)
		if strings.HasPrefix(line, NoNewline[:2]) && hunk != nil && len(hunk.Lines) > 0 {
			// Strip the synthetic trailing newline from the preceding line.
			last := &hunk.Lines[len(hunk.Lines)-1]
			*last = strings.TrimSuffix(*last, "\n")
			continue
		}
		if inside && counted {
			switch {
			case strings.HasPrefix(line, " "), bare == "":
				if bare == "" {
					line = " " + line
				}
				old, updated = old-1, updated-1
			case strings.HasPrefix(line, "-"):
				old--
			case strings.HasPrefix(line, "+"):
				updated--
			default:
				// End the hunk early if a non-hunk line appears.
				closeHunk()
				i--
				continue
			}
			hunk.Lines = append(hunk.Lines, line)
			continue
		}
		switch {
		case strings.HasPrefix(line, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ "):
			closeFile()
			name := func(header string) string {
				named, _, _ := strings.Cut(strings.TrimRight(header[4:], "\r\n"), "\t")
				return strings.TrimSpace(named)
			}
			file = &File{From: name(line), To: name(lines[i+1])}
			i++
		case strings.HasPrefix(line, "@@") && file != nil:
			closeHunk()
			if parsed, ok := head(bare); ok {
				hunk, old, updated, counted = &parsed, parsed.OldCount, parsed.NewCount, true
			} else {
				hunk = &Hunk{Head: bare}
			}
		case file != nil && (strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") || strings.HasPrefix(line, " ")):
			if hunk == nil || counted {
				closeHunk()
				hunk = &Hunk{}
			}
			hunk.Lines = append(hunk.Lines, line)
		case bare == "":
			// Close any open hunk at blank separator lines.
			closeHunk()
		default:
			// Collect non-diff text outside file headers into a separate Notes entry.
			if file == nil || file.From != "" || file.To != "" || len(file.Hunks) > 0 || hunk != nil {
				closeFile()
				file = &File{}
			}
			file.Notes = append(file.Notes, bare)
		}
	}
	closeFile()
	return files
}

// Apply applies (or reverses when back is true) hunks against text, verifying context and removed lines.
func Apply(text string, hunks []Hunk, back bool) (string, bool) {
	lines := Lines(text)
	var out strings.Builder
	at := 0
	for _, h := range hunks {
		start, count := h.OldStart, h.OldCount
		take, give := byte('-'), byte('+')
		if back {
			start, count, take, give = h.NewStart, h.NewCount, '+', '-'
		}
		if start < 1 || start-1 < at || start-1+count > len(lines) {
			return "", false
		}
		for ; at < start-1; at++ {
			out.WriteString(lines[at])
		}
		for _, line := range h.Lines {
			switch line[0] {
			case ' ', take:
				if at >= len(lines) || lines[at] != line[1:] {
					return "", false
				}
				at++
				if line[0] == ' ' {
					out.WriteString(line[1:])
				}
			case give:
				out.WriteString(line[1:])
			}
		}
		if at != start-1+count {
			return "", false
		}
	}
	for ; at < len(lines); at++ {
		out.WriteString(lines[at])
	}
	return out.String(), true
}

// Kind classifies a line in a unified diff.
type Kind int

const (
	// Header is a file header or metadata line outside any hunk.
	Header Kind = iota
	// Head is a @@ hunk header line.
	Head
	// Context is a hunk line both sides have.
	Context
	// Added is a hunk line the change adds.
	Added
	// Removed is a hunk line the change removes.
	Removed
	// Note is a backslash annotation such as NoNewline.
	Note
)

// Kinds classifies each line of a unified diff given without line breaks. Inside a hunk whose header counts its lines, a line starting
// with "---" or "+++" is a removed or added line, and the hunk ends when its counts run out. A hunk whose header carries no counts
// (a combined diff's "@@@") holds every following signed line until a header line.
func Kinds(lines []string) []Kind {
	out := make([]Kind, len(lines))
	old, updated, loose := 0, 0, false
	for i, line := range lines {
		counted := old > 0 || updated > 0
		header := strings.HasPrefix(line, "diff ") || strings.HasPrefix(line, "index ") ||
			strings.HasPrefix(line, "--- ") && i+1 < len(lines) && strings.HasPrefix(lines[i+1], "+++ ")
		switch {
		case strings.HasPrefix(line, `\`) && i > 0 && out[i-1] != Header:
			out[i] = Note
		case counted && strings.HasPrefix(line, "+"):
			out[i], updated = Added, max(updated-1, 0)
		case counted && strings.HasPrefix(line, "-"):
			out[i], old = Removed, max(old-1, 0)
		case counted && (strings.HasPrefix(line, " ") || line == ""):
			out[i], old, updated = Context, max(old-1, 0), max(updated-1, 0)
		case strings.HasPrefix(line, "@@"):
			out[i] = Head
			h, ok := head(line)
			old, updated, loose = h.OldCount, h.NewCount, !ok
			if !ok {
				old, updated = 0, 0
			}
		case loose && !header && strings.HasPrefix(line, "+"):
			out[i] = Added
		case loose && !header && strings.HasPrefix(line, "-"):
			out[i] = Removed
		case loose && !header && strings.HasPrefix(line, " "):
			out[i] = Context
		default:
			out[i], old, updated, loose = Header, 0, 0, false
		}
	}
	return out
}
