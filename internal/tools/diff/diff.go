// Package diff compares sequences the way Python's difflib does: matching blocks and opcodes of a sequence matcher, the similarity
// ratio of two texts, and unified diffs of their lines. It reads unified diffs back too: into the files and hunks they hold, applied to
// a text or taken back from it, and line by line as what each line is
package diff

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Run of size equal elements starting at I in a and J in b
type Match struct{ I, J, Size int }

// Change turning a[I1:I2] into b[J1:J2]: equal, replace, delete or insert
type Opcode struct {
	Tag            string
	I1, I2, J1, J2 int
}

// Finds the longest matching blocks of two sequences, elements of b that are junk or too popular left out of the index
type Matcher[T comparable] struct {
	a, b    []T
	b2j     map[T][]int
	junk    map[T]bool
	blocks  []Match
	opcodes []Opcode
}

// Matcher over a and b. Isjunk may be nil, and autojunk drops elements of b more popular than one percent past 200 of them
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

// Matcher over the characters of two texts
func Runes(a, b string) *Matcher[rune] {
	return New[rune](nil, []rune(a), []rune(b), true)
}

// Similarity of two texts from zero to one, twice the characters they share over the characters of both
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

// Matching blocks in order, adjacent ones joined, ending with a block of size zero at the ends of both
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

// Changes turning a into b, equal runs included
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

// Opcodes in groups of changes with up to n equal elements of context around them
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

// Similarity from zero to one, twice the matched elements over the elements of both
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

// Range of a hunk header, start,length with the forms difflib prints for one line and for none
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

// What a unified diff writes under a line that ends its text without a line end
const NoNewline = `\ No newline at end of file`

// Whether a line carries a line end of its own, which only the last line of a text may lack
func Ends(line string) bool {
	switch r, _ := utf8.DecodeLastRuneInString(line); r {
	case '\n', '\r', '\v', '\f', '\x1c', '\x1d', '\x1e', '\u0085', '\u2028', '\u2029':
		return true
	}
	return false
}

// Unified diff of lines that keep their own line ends, under the two file names with n lines of context, empty when they are equal. A
// line that carries no line end, the last of a text that ends without one, is closed and marked as such, so every line of the diff
// stands on a line of its own
func Unified(a, b []string, from, to string, n int) string {
	var out strings.Builder
	put := func(sign, line string) {
		out.WriteString(sign + line)
		if !Ends(line) {
			out.WriteString("\n" + NoNewline + "\n")
		}
	}
	for _, group := range New[string](nil, a, b, true).Grouped(n) {
		if out.Len() == 0 {
			out.WriteString("--- " + from + "\n+++ " + to + "\n")
		}
		first, last := group[0], group[len(group)-1]
		out.WriteString("@@ -" + span(first.I1, last.I2) + " +" + span(first.J1, last.J2) + " @@\n")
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

// Unified diff of two texts under a/ and b/ names of the file
func Files(before, after, name string) string {
	return Unified(Lines(before), Lines(after), "a/"+name, "b/"+name, 3)
}

// Lines of a text each with its line end, at every break a text editor knows: \n, \r\n, \r, vertical tab, form feed, the file, group and
// record separators, next line and the Unicode line and paragraph separators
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

// Lines of a text without their line ends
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

// One file of a unified diff
type File struct {
	// Names of the file before and after as the headers give them, /dev/null for a file that is not there
	From, To string
	Hunks    []Hunk
	// Lines of the file's part that belong to no hunk, such as the note of a file that was moved, without their line ends
	Notes []string
}

// One run of changed lines of a file with the lines around it
type Hunk struct {
	// Its head as written, empty for a hunk that has none
	Head string
	// Where the run starts in the file before and after, counted from one, and how many lines it spans in each. Zero starts for a hunk
	// whose head gives none
	OldStart, OldCount, NewStart, NewCount int
	// Its lines, each with the sign it starts with, a space, a minus or a plus, and the line end the file gives it
	Lines []string
}

// What the hunk takes out of the file and what it puts in, the lines around the change in both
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

// Name of the file a part of a diff is about, as the tools write it: the name after the change without its b/, otherwise the one before
// without its a/
func (f File) Name() string {
	if f.To != "" && f.To != "/dev/null" {
		return strings.TrimPrefix(f.To, "b/")
	}
	if f.From != "/dev/null" {
		return strings.TrimPrefix(f.From, "a/")
	}
	return ""
}

// Reads the numbers of a hunk head, such as @@ -3,7 +3,9 @@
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
		// A range of no lines names the line before it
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

// The files of a unified diff, such as the one a patch answers with: each with its hunks, read by the counts of their heads, so a line
// taken out that starts with two more dashes is no new file. The lines of a part that has no hunk head are one hunk without a place
func Parse(text string) []File {
	var files []File
	var file *File
	var hunk *Hunk
	// Lines the hunk being read still has to give of the file before and after, none for a hunk without a head, which runs to the next
	// file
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
			// The line above ends its text without a line end, which the diff gave it to stand on a line of its own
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
				// What is no line of a hunk ends it short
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
			// An empty line parts the diffs of two files
			closeHunk()
		default:
			// What is said outside the diff of a file stands apart from the files around it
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

// The text of a file with the hunks of its diff applied, or with back the text before them: false when the text is not the one the
// hunks were made for, each hunk checked against the lines it names before it is applied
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

// What a line of a diff is
type Kind int

const (
	// A line outside the hunks, such as the headers that name a file
	Header Kind = iota
	// The head of a hunk
	Head
	// A line of a hunk: one around the change, one put in, one taken out
	Context
	Added
	Removed
	// What a diff says of the line above, such as that it ends its file without a line end
	Note
)

// What each line of a unified diff is, such as the one git writes, the lines given without their line ends. The lines of a hunk are told
// by the counts of its head, so a line taken out that starts with two more dashes is no header of a file. A hunk whose head gives no
// counts, such as one of a merge, runs to the next header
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
