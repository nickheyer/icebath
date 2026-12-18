package gateway

import (
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// span is a half-open byte range of a text.
type span struct {
	start, end int
}

// Patterns shared by the code-region and literal-region scans. Every scan is linear: backtick runs are indexed once by width, so an
// unclosed run never rescans the rest of the text.
var (
	fenceCloseLine = lazyRegexp("^[ \t]*(?:(?:>[ \t]*|[-+*][ \t]+|\\d+[.)][ \t]+))*(`{3,}|~{3,})[ \t]*\r?$")
	listItemLine   = lazyRegexp(`^[ \t]*(?:[-+*]|\d+[.)])[ \t]`)
	indentedLine   = lazyRegexp(`^(?: {4}| {0,3}\t)`)
	backtickRun    = lazyRegexp("`+")
	htmlCodeOpen   = lazyRegexp(`(?i)<(pre|code)\b[^<>\n]*>`)
	htmlCodeClose  = lazyRegexp(`(?i)</(pre|code)[ \t]*>`)
	// richProtected matches fenced code blocks and pipe tables, whose newlines Telegram renders natively.
	richProtected = lazyRegexp("(?m)(?:```[^\\n]*\\n[\\s\\S]*?```)|(?:^[^\\n]*\\|[^\\n]*\\n[ \\t]*\\|?[ \\t]*:?-+:?[ \\t]*" +
		"(?:\\|[ \\t]*:?-+:?[ \\t]*)+\\|?[ \\t]*(?:\\n[^\\n]*\\|[^\\n]*)*)")
	// emailToken spots an email-shaped token, which Telegram's rich entity detection may turn into an invalid email entity.
	emailToken = lazyRegexp("(?i)[A-Z0-9.!#$%&'*+/=?^_`{|}~-]+@[A-Z0-9](?:[A-Z0-9-]{0,61}[A-Z0-9])?(?:\\.[A-Z0-9](?:[A-Z0-9-]{0,61}[A-Z0-9])?)+")
	// mdLink matches a Markdown link whose target may hold one level of parentheses.
	mdLink = lazyRegexp(`\[([^\]]+)\]\(([^()]*(?:\([^()]*\)[^()]*)*)\)`)
	// openable matches a link target Telegram can open: a scheme URL or a bare domain.
	openable = lazyRegexp(`(?i)^(?:[a-z][a-z0-9+.-]*:[^\s@]\S*|[a-z0-9-]+(?:\.[a-z0-9-]+)+(?:[/?#:]\S*)?)$`)
	// bracketMath matches \[...\] and \(...\) math, which the rich client typesets itself.
	bracketMath = lazyRegexp(`\\\[[\s\S]*?\\\]|\\\([\s\S]*?\\\)`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// blockPrefixLen returns the length of the quote and list markers at the start of line that a fence may sit behind.
func blockPrefixLen(line string) int {
	i := skipBlank(line, 0)
	for i < len(line) {
		switch c := line[i]; {
		case c == '>':
			i = skipBlank(line, i+1)
		case strings.IndexByte("-+*", c) >= 0 && i+1 < len(line) && blankByte(line[i+1]):
			i = skipBlank(line, i+1)
		case isASCIIDigit(c):
			j := i
			for j < len(line) && isASCIIDigit(line[j]) {
				j++
			}
			if j+1 >= len(line) || (line[j] != '.' && line[j] != ')') || !blankByte(line[j+1]) {
				return i
			}
			i = skipBlank(line, j+1)
		default:
			return i
		}
	}
	return i
}

// skipBlank returns the index of the first byte at or after i in s that is not a space or tab.
func skipBlank(s string, i int) int {
	for i < len(s) && blankByte(s[i]) {
		i++
	}
	return i
}

// blankByte reports whether c is a space or tab.
func blankByte(c byte) bool { return c == ' ' || c == '\t' }

// isASCIIDigit reports whether c is an ASCII digit.
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }

// isASCIILetter reports whether c is an ASCII letter.
func isASCIILetter(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

// fenceRun returns the fence opening line at byte at: three or more backticks with no backtick later on the line, or three or more tildes.
func fenceRun(line string, at int) string {
	if at >= len(line) || line[at] != '`' && line[at] != '~' {
		return ""
	}
	end := at
	for end < len(line) && line[end] == line[at] {
		end++
	}
	if end-at < 3 || line[at] == '`' && strings.IndexByte(line[end:], '`') >= 0 {
		return ""
	}
	return line[at:end]
}

// leadinFence returns the backtick fence a line opens after lead-in prose ("Here is the code: ```bash") and its offset, when the run
// ends the line with at most an info word after it.
func leadinFence(line string) (string, int) {
	at := strings.Index(line, "```")
	if at < 0 {
		return "", 0
	}
	end := at
	for end < len(line) && line[end] == '`' {
		end++
	}
	rest := strings.TrimRight(strings.TrimSuffix(line[end:], "\r"), " \t")
	if strings.ContainsAny(rest, "` \t\n\v\f\r") {
		return "", 0
	}
	return line[at:end], at
}

// closingRun returns the fence run a line closes a block with, or empty when the line is not a closing fence.
func closingRun(line string) string {
	found := fenceCloseLine().FindStringSubmatch(line)
	if found == nil {
		return ""
	}
	return found[1]
}

// lineSpans returns the byte range of every line of text, each excluding its newline.
func lineSpans(text string) []span {
	var out []span
	start := 0
	for {
		at := strings.IndexByte(text[start:], '\n')
		if at < 0 {
			return append(out, span{start, len(text)})
		}
		out = append(out, span{start, start + at})
		start += at + 1
	}
}

// blockRegions returns fenced blocks (closed by a fence of the same character at least as long, or open to the end of a streamed draft;
// a lead-in fence only when a later line closes it) and indented code blocks.
func blockRegions(text string) []span {
	var regions []span
	var fenceChar byte
	fenceWidth, fenceStart := 0, -1
	indented := -1
	prevBlank, inList := true, false
	lines := lineSpans(text)
	indent, item := indentedLine(), listItemLine()
	var closerAfter []int
	for i, ln := range lines {
		line := text[ln.start:ln.end]
		if fenceStart >= 0 {
			if run := closingRun(line); run != "" && run[0] == fenceChar && len(run) >= fenceWidth {
				regions = append(regions, span{fenceStart, ln.end})
				fenceStart, prevBlank = -1, false
			}
			continue
		}
		blank := strings.TrimSpace(line) == ""
		if indented >= 0 && !blank && !indent.MatchString(line) {
			regions = append(regions, span{indented, ln.start - 1})
			indented = -1
		}
		at := blockPrefixLen(line)
		run := fenceRun(line, at)
		if run == "" {
			if lead, leadAt := leadinFence(line); lead != "" {
				if closerAfter == nil {
					closerAfter = widestCloserAfter(text, lines)
				}
				if closerAfter[i] >= len(lead) {
					run, at = lead, leadAt
				}
			}
		}
		if indented < 0 && run != "" {
			fenceChar, fenceWidth, fenceStart = run[0], len(run), ln.start+at
			continue
		}
		switch {
		case indented < 0 && !blank && prevBlank && !inList && indent.MatchString(line):
			indented = ln.start
		case !blank && indented < 0:
			inList = item.MatchString(line) || inList && blankByte(line[0])
		}
		prevBlank = blank
	}
	switch {
	case fenceStart >= 0:
		regions = append(regions, span{fenceStart, len(text)})
	case indented >= 0:
		regions = append(regions, span{indented, len(text)})
	}
	return regions
}

// widestCloserAfter returns, for each line index, the widest backtick closing-fence line after it (0 when none).
func widestCloserAfter(text string, lines []span) []int {
	widest, out := 0, make([]int, len(lines))
	for i := len(lines) - 1; i >= 0; i-- {
		out[i] = widest
		if run := closingRun(text[lines[i].start:lines[i].end]); run != "" && run[0] == '`' {
			widest = max(widest, len(run))
		}
	}
	return out
}

// blankLines returns the offset of every newline in text[lo:hi] that begins a blank line.
func blankLines(text string, lo, hi int) []int {
	var out []int
	for i := lo; i < hi; {
		at := strings.IndexByte(text[i:hi], '\n')
		if at < 0 {
			break
		}
		at += i
		j := skipBlank(text[:hi], at+1)
		if j < hi && text[j] == '\n' {
			out = append(out, at)
			i = j
			continue
		}
		i = at + 1
	}
	return out
}

// htmlTag is an opening <pre> or <code> tag.
type htmlTag struct {
	start, end int
	name       string
}

// inlineRegions returns backtick code spans and <pre>/<code> elements in text[lo:hi], left to right. A backtick run closes at the next
// run of exactly its width before a blank line; an unclosed run is literal and the scan goes on after it.
func inlineRegions(text string, lo, hi int, html bool) []span {
	var runs []span
	for _, found := range backtickRun().FindAllStringIndex(text[lo:hi], -1) {
		runs = append(runs, span{lo + found[0], lo + found[1]})
	}
	byWidth := map[int][]int{}
	for k, run := range runs {
		byWidth[run.end-run.start] = append(byWidth[run.end-run.start], k)
	}
	blanks := blankLines(text, lo, hi)
	closes := map[string][]int{}
	for _, found := range htmlCodeClose().FindAllStringSubmatchIndex(text[lo:hi], -1) {
		name := strings.ToLower(text[lo+found[2] : lo+found[3]])
		closes[name] = append(closes[name], lo+found[0])
	}
	var tags []htmlTag
	if html {
		for _, found := range htmlCodeOpen().FindAllStringSubmatchIndex(text[lo:hi], -1) {
			tags = append(tags, htmlTag{lo + found[0], lo + found[1], strings.ToLower(text[lo+found[2] : lo+found[3]])})
		}
	}
	var regions []span
	pos, k, h := lo, 0, 0
	for k < len(runs) || h < len(tags) {
		if h < len(tags) && (k == len(runs) || tags[h].start < runs[k].start) {
			tag := tags[h]
			h++
			if tag.start < pos {
				continue
			}
			ends := closes[tag.name]
			if j := sort.SearchInts(ends, tag.end); j < len(ends) {
				end := ends[j] + strings.IndexByte(text[ends[j]:], '>') + 1
				regions = append(regions, span{tag.start, end})
				pos = end
			}
			continue
		}
		run := runs[k]
		k++
		if run.start < pos {
			continue
		}
		same := byWidth[run.end-run.start]
		j := sort.SearchInts(same, k)
		if j == len(same) {
			continue
		}
		closer := runs[same[j]]
		if b := sort.SearchInts(blanks, run.end); b < len(blanks) && blanks[b] < closer.start {
			continue
		}
		regions = append(regions, span{run.start, closer.end})
		pos, k = closer.end, same[j]+1
	}
	return regions
}

// codeRegions returns the sorted, disjoint spans of text that are code; html includes <pre>/<code> elements.
func codeRegions(text string, html bool) []span {
	var regions []span
	pos := 0
	for _, block := range append(blockRegions(text), span{len(text), len(text)}) {
		regions = append(regions, inlineRegions(text, pos, max(block.start, pos), html)...)
		if block.end > block.start {
			regions = append(regions, block)
		}
		pos = max(pos, block.end)
	}
	return regions
}

// outsideCode applies transform to each stretch of text between code regions, keeping code verbatim.
func outsideCode(text string, transform func(string) string) string {
	var out strings.Builder
	pos := 0
	for _, region := range codeRegions(text, true) {
		if region.start < pos {
			continue
		}
		out.WriteString(transform(text[pos:region.start]))
		out.WriteString(text[region.start:region.end])
		pos = region.end
	}
	out.WriteString(transform(text[pos:]))
	return out.String()
}

// literal kinds found by the literal-region scan.
const (
	literalFence = iota + 1
	literalMath
	literalSpan
	literalHash
)

// literal is a fenced block, display math, inline code span, or a block-start hash run the literal-region scan found.
type literal struct {
	start, end int
	kind       int
	// prefixEnd is where the block prefix before a fence or hash run ends; fence is the fence run and hashes the hash count.
	prefixEnd int
	fence     string
	hashes    int
}

// literalIndex holds the positions the literal-region scan bisects: backtick runs by start and width, paragraph breaks, display math
// delimiters and the line ends display math cannot cross.
type literalIndex struct {
	runStarts, runEnds []int
	byWidth            map[int][]int
	breaks             []int
	delims             []int
	mathBreaks         []int
}

// literals returns the code and math regions of a rich Markdown text in order, plus block-start hash runs when hashes is true. A fence
// opens only at a line start after quote or list markers and closes as CommonMark closes it; display math closes only before the next
// backtick, blank line, or fence opener; an inline span closes at the next run of its width inside the same paragraph.
func literals(text string, hashes bool) []literal {
	index := literalIndex{byWidth: map[int][]int{}}
	for _, found := range backtickRun().FindAllStringIndex(text, -1) {
		index.runStarts = append(index.runStarts, found[0])
		index.runEnds = append(index.runEnds, found[1])
		index.byWidth[found[1]-found[0]] = append(index.byWidth[found[1]-found[0]], found[0])
	}
	index.breaks = paragraphBreaks(text)
	for i := 0; ; {
		at := strings.Index(text[i:], "$$")
		if at < 0 {
			break
		}
		index.delims = append(index.delims, i+at)
		i += at + 2
	}
	index.mathBreaks = mathBreaks(text)
	var out []literal
	for pos := 0; ; {
		found, ok := nextLiteral(text, pos, hashes)
		if !ok {
			return out
		}
		switch found.kind {
		case literalFence:
			containers, most, laid := fenceLayout(text, found)
			if !laid {
				pos = found.prefixEnd
				continue
			}
			found.end = fenceEnd(text, found, containers, most)
			out = append(out, found)
			pos = found.end
		case literalMath:
			end := index.mathEnd(found.end, len(text))
			if end > found.end {
				found.end = end
				out = append(out, found)
			}
			pos = end
		case literalHash:
			out = append(out, found)
			pos = found.end
		default:
			start := found.start
			end := index.runEnds[sort.SearchInts(index.runStarts, start+1)-1]
			slash := start
			for slash > 0 && text[slash-1] == '\\' {
				slash--
			}
			start += (start - slash) % 2
			same := index.byWidth[end-start]
			i := sort.SearchInts(same, end+1)
			b := sort.SearchInts(index.breaks, end)
			if start < end && i < len(same) && (b == len(index.breaks) || same[i] < index.breaks[b]) {
				pos = same[i] + end - start
				out = append(out, literal{start: start, end: pos, kind: literalSpan})
				continue
			}
			pos = end
		}
	}
}

// nextLiteral finds the leftmost literal-region token at or after pos: a fence opener or hash run at a line start, a backtick, or "$$".
func nextLiteral(text string, pos int, hashes bool) (literal, bool) {
	for i := pos; i < len(text); i++ {
		if i == 0 || text[i-1] == '\n' {
			lineEnd := strings.IndexByte(text[i:], '\n')
			if lineEnd < 0 {
				lineEnd = len(text)
			} else {
				lineEnd += i
			}
			line := text[i:lineEnd]
			prefix := blockPrefixLen(line)
			if run := fenceRun(line, prefix); run != "" {
				return literal{start: i, end: lineEnd, kind: literalFence, prefixEnd: i + prefix, fence: run}, true
			}
			if text[i] != '`' && !strings.HasPrefix(text[i:], "$$") && hashes {
				count := 0
				for prefix+count < len(line) && line[prefix+count] == '#' {
					count++
				}
				if count > 0 && prefix+count < len(line) {
					if r, _ := utf8.DecodeRuneInString(line[prefix+count:]); !unicode.IsSpace(r) && r != '#' {
						return literal{start: i, end: i + prefix + count, kind: literalHash, prefixEnd: i + prefix, hashes: count}, true
					}
				}
			}
		}
		switch {
		case text[i] == '`':
			return literal{start: i, end: i + 1, kind: literalSpan}, true
		case text[i] == '$' && i+1 < len(text) && text[i+1] == '$':
			return literal{start: i, end: i + 2, kind: literalMath}, true
		}
	}
	return literal{}, false
}

// paragraphBreaks returns the offsets a code span cannot cross: the start of a line that a blank line, a heading, a list item, or a fence
// opener begins, and the end of every one-line heading.
func paragraphBreaks(text string) []int {
	var out []int
	for _, ln := range lineSpans(text) {
		if ln.start > 0 && interrupts(text[ln.start:ln.end], ln.end < len(text)) {
			out = append(out, ln.start)
		}
		if heading(text[ln.start:ln.end]) && ln.end < len(text) {
			out = append(out, ln.end)
		}
	}
	return out
}

// interrupts reports whether line ends the paragraph above it: a blank line, a heading, a list item (an ordered item only at 1), or a
// fence opener. more is false for the last line of the text.
func interrupts(line string, more bool) bool {
	if strings.Trim(line, " \t") == "" && more {
		return true
	}
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 {
		return false
	}
	rest := line[spaces:]
	if count := hashRun(rest); count >= 1 && count <= 6 && (count == len(rest) || blankByte(rest[count])) {
		return true
	}
	quoted := rest
	for strings.HasPrefix(quoted, ">") {
		quoted = strings.TrimLeft(quoted[1:], " \t")
	}
	if marker := itemMarker(quoted, 0); marker > 0 && marker < len(quoted) && blankByte(quoted[marker]) {
		after := skipBlank(quoted, marker)
		if after < len(quoted) {
			if r, _ := utf8.DecodeRuneInString(quoted[after:]); !unicode.IsSpace(r) {
				return true
			}
		}
	}
	contained := rest
	for {
		switch {
		case strings.HasPrefix(contained, ">"):
			contained = strings.TrimLeft(contained[1:], " \t")
			continue
		}
		if marker := itemMarker(contained, 0); marker > 0 && marker < len(contained) && blankByte(contained[marker]) {
			contained = contained[skipBlank(contained, marker):]
			continue
		}
		break
	}
	return fenceRun(contained, 0) != ""
}

// itemMarker returns the length of a list marker at the start of s: a bullet, or an ordinal of at most most digits followed by . or ),
// where most 0 accepts only "1." and "1)". It returns 0 when s starts with none.
func itemMarker(s string, most int) int {
	if s == "" {
		return 0
	}
	if strings.IndexByte("-+*", s[0]) >= 0 {
		return 1
	}
	if most == 0 {
		if strings.HasPrefix(s, "1.") || strings.HasPrefix(s, "1)") {
			return 2
		}
		return 0
	}
	digits := 0
	for digits < len(s) && isASCIIDigit(s[digits]) {
		digits++
	}
	if digits == 0 || digits > most || digits >= len(s) || s[digits] != '.' && s[digits] != ')' {
		return 0
	}
	return digits + 1
}

// hashRun returns the number of '#' bytes at the start of s.
func hashRun(s string) int {
	count := 0
	for count < len(s) && s[count] == '#' {
		count++
	}
	return count
}

// heading reports whether line is an ATX heading: up to three spaces, one to six hashes, then nothing or a space or tab.
func heading(line string) bool {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 {
		return false
	}
	count := hashRun(line[spaces:])
	return count >= 1 && count <= 6 && (spaces+count == len(line) || blankByte(line[spaces+count]))
}

// mathBreaks returns the offset of every newline display math cannot cross: one before a blank line (also inside a quote) or before a
// tilde fence opener.
func mathBreaks(text string) []int {
	var out []int
	for _, ln := range lineSpans(text) {
		if ln.start == 0 {
			continue
		}
		line := text[ln.start:ln.end]
		quoted := strings.TrimLeft(line, " \t")
		for strings.HasPrefix(quoted, ">") {
			quoted = strings.TrimLeft(quoted[1:], " \t")
		}
		if quoted == "" {
			out = append(out, ln.start-1)
			continue
		}
		spaces := 0
		for spaces < len(line) && line[spaces] == ' ' {
			spaces++
		}
		if spaces > 3 {
			continue
		}
		contained := line[spaces:]
		for {
			if strings.HasPrefix(contained, ">") {
				contained = strings.TrimLeft(contained[1:], " \t")
				continue
			}
			if marker := itemMarker(contained, len(contained)); marker > 0 && marker < len(contained) && blankByte(contained[marker]) {
				contained = contained[skipBlank(contained, marker):]
				continue
			}
			break
		}
		if strings.HasPrefix(contained, "~~~") {
			out = append(out, ln.start-1)
		}
	}
	return out
}

// mathEnd returns the end of the display math whose "$$" ends at after, or after when that "$$" is literal: its closer must precede the
// next backtick and the next blank line or fence opener. With neither a closer nor anything after it (a streamed draft mid-formula) the
// math runs to the end.
func (x literalIndex) mathEnd(after, size int) int {
	i, b, t := sort.SearchInts(x.delims, after), sort.SearchInts(x.mathBreaks, after), sort.SearchInts(x.runStarts, after)
	limit := size
	if b < len(x.mathBreaks) {
		limit = min(limit, x.mathBreaks[b])
	}
	if t < len(x.runStarts) {
		limit = min(limit, x.runStarts[t])
	}
	switch {
	case i < len(x.delims) && x.delims[i]+2 <= limit:
		return x.delims[i] + 2
	case i == len(x.delims) && limit == size:
		return size
	}
	return after
}

// expandTabs expands tabs in s to four-column tab stops counted from the start of s.
func expandTabs(s string) string {
	if !strings.Contains(s, "\t") {
		return s
	}
	var out strings.Builder
	column := 0
	for _, r := range s {
		switch r {
		case '\t':
			pad := 4 - column%4
			out.WriteString(strings.Repeat(" ", pad))
			column += pad
		case '\n', '\r':
			out.WriteRune(r)
			column = 0
		default:
			out.WriteRune(r)
			column++
		}
	}
	return out.String()
}

// containerMarkers returns the containers a fence prefix opens (-1 for a quote marker each line repeats, n for a list item's content
// indent) and the opener's own indent past them.
func containerMarkers(prefix string) ([]int, int) {
	var containers []int
	pos := 0
	for pos < len(prefix) {
		at := skipBlank(prefix, pos)
		switch {
		case at < len(prefix) && prefix[at] == '>':
			end := at + 1
			if end < len(prefix) && blankByte(prefix[end]) {
				end++
			}
			containers = append(containers, -1)
			pos = end
			continue
		case at < len(prefix):
			marker := itemMarker(prefix[at:], len(prefix))
			if marker > 0 && at+marker < len(prefix) && blankByte(prefix[at+marker]) {
				end := skipBlank(prefix, at+marker)
				containers = append(containers, len(expandTabs(prefix[pos:end])))
				pos = end
				continue
			}
		}
		break
	}
	return containers, len(expandTabs(prefix[pos:]))
}

// previousLine returns the last non-blank line before the line starting at pos, with tabs expanded.
func previousLine(text string, pos int) (string, bool) {
	for end := pos - 1; end > 0; {
		start := strings.LastIndexByte(text[:end], '\n') + 1
		if strings.TrimSpace(text[start:end]) != "" {
			return expandTabs(text[start:end]), true
		}
		end = start - 1
	}
	return "", false
}

// listItemEnd returns where the list marker at the start of line and its following blanks end, when line opens a list item.
func listItemEnd(line string) (int, bool) {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	marker := itemMarker(line[spaces:], 9)
	if marker == 0 {
		return 0, false
	}
	at := spaces + marker
	after := skipBlank(line, at)
	switch {
	case after == len(line):
		return after, true
	case after > at:
		if r, _ := utf8.DecodeRuneInString(line[after:]); !unicode.IsSpace(r) {
			return after, true
		}
	}
	return 0, false
}

// fenceLayout returns the containers holding the fence found opens and the most a closer may be indented past them, or false when the
// line is not a fence. An indented opener with no markers of its own belongs to the list item on the line above; one indented four or more
// columns past every container is paragraph text or an indented code block.
func fenceLayout(text string, found literal) ([]int, int, bool) {
	containers, indent := containerMarkers(text[found.start:found.prefixEnd])
	if len(containers) > 0 || indent == 0 {
		return containers, 3, indent < 4
	}
	line, has := previousLine(text, found.start)
	itemEnd, item := 0, false
	if has {
		itemEnd, item = listItemEnd(line)
	}
	width := 0
	if item {
		width = itemEnd
		if itemEnd == len(line) {
			width = len(strings.TrimRightFunc(line[:itemEnd], unicode.IsSpace)) + 1
		}
	}
	cut := max(found.start-1, 0)
	above := text[strings.LastIndexByte(text[:cut], '\n')+1 : cut]
	if item && itemEnd == len(line) && strings.TrimSpace(above) == "" {
		item = false
	}
	switch {
	case item && width <= indent:
		indent -= width
		containers = []int{width}
	case has && indent >= 4 && len(line)-len(strings.TrimLeft(line, " ")) >= 2:
		return nil, indent, true
	}
	return containers, 3, indent < 4
}

// fenceEnd returns the end of the fenced block found opens: its closing line, the end of the quote or list item holding it, or the end of
// an unfinished streamed draft.
func fenceEnd(text string, found literal, containers []int, most int) int {
	for lineEnd := found.end; lineEnd < len(text); {
		lineStart := lineEnd + 1
		if next := strings.IndexByte(text[lineStart:], '\n'); next >= 0 {
			lineEnd = lineStart + next
		} else {
			lineEnd = len(text)
		}
		rest := text[lineStart:lineEnd]
		for _, need := range containers {
			if need < 0 {
				spaces := 0
				for spaces < len(rest) && spaces < 3 && rest[spaces] == ' ' {
					spaces++
				}
				if spaces >= len(rest) || rest[spaces] != '>' {
					return lineStart - 1
				}
				rest = rest[spaces+1:]
				if strings.HasPrefix(rest, " ") {
					rest = rest[1:]
				}
				continue
			}
			if strings.TrimSpace(rest) != "" {
				rest = expandTabs(rest)
				if len(rest)-len(strings.TrimLeft(rest, " ")) < need {
					return lineStart - 1
				}
				rest = rest[need:]
			}
		}
		if indent, run, ok := closingFence(expandTabs(rest)); ok && run[0] == found.fence[0] && len(run) >= len(found.fence) && indent <= most {
			return lineEnd
		}
	}
	return len(text)
}

// closingFence splits a whole line holding only a fence run into its indent and run.
func closingFence(line string) (int, string, bool) {
	indent := 0
	for indent < len(line) && line[indent] == ' ' {
		indent++
	}
	if indent == len(line) || line[indent] != '`' && line[indent] != '~' {
		return 0, "", false
	}
	end := indent
	for end < len(line) && line[end] == line[indent] {
		end++
	}
	if end-indent < 3 || strings.Trim(line[end:], " \t") != "" {
		return 0, "", false
	}
	return indent, line[indent:end], true
}

// fenceOpener returns the full fence run opening line (``` or ~~~ and longer runs), or empty.
func fenceOpener(line string) string {
	return fenceRun(line, skipBlank(line, 0))
}

// closesFence reports whether line closes the block fence opened: the opener's character at least as many times, then only whitespace.
func closesFence(line, fence string) bool {
	_, run, ok := closingFence(expandTabs(strings.TrimLeft(line, " \t")))
	return ok && run[0] == fence[0] && len(run) >= len(fence)
}

// escapeHashes keeps "#89" and "#tag" at a block start as prose, including in lists and quotes: Telegram's rich parser reads them as
// headings even without the space standard Markdown requires. Real headings, inline references, code, and escaped hashes are kept.
func escapeHashes(text string) string {
	if !strings.Contains(text, "#") {
		return text
	}
	var out strings.Builder
	last := 0
	for _, found := range literals(text, true) {
		if found.kind != literalHash {
			continue
		}
		out.WriteString(text[last:found.prefixEnd])
		out.WriteString(strings.Repeat(`\#`, found.hashes))
		last = found.end
	}
	out.WriteString(text[last:])
	return out.String()
}

// Block states of separateLists.
const (
	blockNone = iota
	blockParagraph
	blockContainer
)

// separateLists inserts one blank line before an ordered list that directly follows a paragraph: CommonMark lets only a list starting at
// 1 interrupt a paragraph, so "**Label**\n7. item" would otherwise reach Telegram as plain text. List and quote continuations, indented
// lines, fences, and lists starting at 1 are left untouched, and the pass is idempotent.
func separateLists(text string) string {
	spans := literals(text, false)
	lines := strings.Split(text, "\n")
	out := make([]string, 0, len(lines))
	state, offset, at := blockNone, 0, 0
	for _, line := range lines {
		start := offset
		offset += len(line) + 1
		for at < len(spans) && spans[at].end <= start {
			at++
		}
		first, _ := utf8.DecodeRuneInString(line)
		switch {
		case at < len(spans) && spans[at].start < start:
			if spans[at].kind == literalFence {
				state = blockNone
			}
		case strings.TrimSpace(line) == "":
			state = blockNone
		case state == blockParagraph && interruptingItem(line):
			out = append(out, "")
			state = blockContainer
		case containerLine(line):
			state = blockContainer
		case unicode.IsSpace(first):
		case !thematicBreak(strings.TrimSpace(line)):
			if state == blockNone {
				state = blockParagraph
			}
		default:
			state = blockNone
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// interruptingItem reports whether line opens an ordered list item numbered other than 1.
func interruptingItem(line string) bool {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 {
		return false
	}
	rest := line[spaces:]
	if strings.HasPrefix(rest, "1.") || strings.HasPrefix(rest, "1)") {
		return false
	}
	marker := itemMarker(rest, 9)
	if marker == 0 || strings.IndexByte("-+*", rest[0]) >= 0 || marker >= len(rest) || !blankByte(rest[marker]) {
		return false
	}
	after := skipBlank(rest, marker)
	if after >= len(rest) {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest[after:])
	return !unicode.IsSpace(r)
}

// containerLine reports whether line opens a quote or list item.
func containerLine(line string) bool {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 || spaces == len(line) {
		return false
	}
	rest := line[spaces:]
	if rest[0] == '>' {
		return true
	}
	marker := itemMarker(rest, 9)
	return marker > 0 && marker < len(rest) && blankByte(rest[marker])
}

// thematicBreak reports whether line is a thematic break: three or more of the same -, *, or _ marks with optional blanks.
func thematicBreak(line string) bool {
	marks := 0
	for i := 0; i < len(line); i++ {
		switch {
		case strings.IndexByte("-*_", line[i]) >= 0:
			marks++
		case blankByte(line[i]) && marks > 0:
		default:
			return false
		}
	}
	return marks >= 3
}

// richBreaks converts each lone newline (a Markdown soft break) to a hard break for rich messages and separates ordered lists from the
// paragraph above; double newlines, fenced code, and pipe tables are left untouched.
func richBreaks(text string) string {
	if !strings.Contains(text, "\n") {
		return text
	}
	var out strings.Builder
	pos := 0
	for _, found := range richProtected().FindAllStringIndex(text, -1) {
		out.WriteString(hardBreaks(separateLists(text[pos:found[0]])))
		out.WriteString(text[found[0]:found[1]])
		pos = found[1]
	}
	out.WriteString(hardBreaks(separateLists(text[pos:])))
	return out.String()
}

// hardBreaks replaces each newline that neither follows nor precedes another newline with a two-space hard break.
func hardBreaks(text string) string {
	if !strings.Contains(text, "\n") {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' && (i == 0 || text[i-1] != '\n') && (i+1 == len(text) || text[i+1] != '\n') {
			out.WriteString("  \n")
			continue
		}
		out.WriteByte(text[i])
	}
	return out.String()
}

// degradeLinks turns [label](target) into label when Telegram cannot open target, keeping code verbatim.
func degradeLinks(markdown string) string {
	if !strings.Contains(markdown, "](") {
		return markdown
	}
	links, opens := mdLink(), openable()
	return outsideCode(markdown, func(prose string) string {
		return links.ReplaceAllStringFunc(prose, func(link string) string {
			parts := links.FindStringSubmatch(link)
			if opens.MatchString(strings.TrimSpace(parts[2])) {
				return link
			}
			return parts[1]
		})
	})
}

// richMarkdown returns the markdown sent in a rich message and whether Telegram's entity detection must be skipped: LaTeX macros in
// prose become Unicode, block-start hashes stay prose, soft breaks become hard breaks, currency dollars are escaped so two amounts never
// pair as inline math, and links Telegram cannot open become their labels. An email-shaped token turns entity detection off because
// Telegram may otherwise reject the whole message for an invalid email entity.
func richMarkdown(content string) (string, bool) {
	markdown := degradeLinks(escapeCurrency(richBreaks(escapeHashes(normalizeRichLatex(content)))))
	return markdown, emailToken().MatchString(content)
}

// richPayload returns the rich_message object for content.
func richPayload(content string) map[string]any {
	markdown, skip := richMarkdown(content)
	payload := map[string]any{"markdown": markdown}
	if skip {
		payload["skip_entity_detection"] = true
	}
	return payload
}

// wordRune reports whether r is a word character: a letter, a number, or an underscore.
func wordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_'
}

// runeAt decodes the rune at byte i of s, returning -1 past the end.
func runeAt(s string, i int) (rune, int) {
	if i < 0 || i >= len(s) {
		return -1, 0
	}
	return utf8.DecodeRuneInString(s[i:])
}

// runeBefore decodes the rune ending at byte i of s, returning -1 at the start.
func runeBefore(s string, i int) rune {
	if i <= 0 {
		return -1
	}
	r, _ := utf8.DecodeLastRuneInString(s[:i])
	return r
}

// dollar is one match of the rich dollar scan: math or an escaped dollar the client keeps, or a currency dollar to escape.
type dollar struct {
	start, end int
	keep       bool
}

// dollars scans prose for display math ($$...$$), inline math ($x$), digit-led formulas ($2+2$, $4$, $2x + 1$), escaped dollars, and
// currency dollars (a lone $ before an amount, or after a currency prefix such as R$ or US$). Telegram's rich Markdown pairs any two bare
// dollars as inline LaTeX, so "$395k vs $483k" otherwise renders as one garbled math span.
func dollars(prose string) []dollar {
	var out []dollar
	for i := 0; i < len(prose); {
		if end, keep, ok := dollarAt(prose, i); ok {
			out = append(out, dollar{i, end, keep})
			i = end
			continue
		}
		_, size := utf8.DecodeRuneInString(prose[i:])
		i += size
	}
	return out
}

// dollarAt matches the dollar scan at byte i of s, trying the kept forms before the currency forms.
func dollarAt(s string, i int) (int, bool, bool) {
	if s[i] == '\\' {
		if i+1 < len(s) && s[i+1] == '$' {
			return i + 2, true, true
		}
		return 0, false, false
	}
	if s[i] != '$' {
		return 0, false, false
	}
	prev := runeBefore(s, i)
	next, size := runeAt(s, i+1)
	if next == '$' {
		if end, ok := displayMath(s, i); ok {
			return end, true, true
		}
	}
	if next != -1 && !wordRune(prev) && prev != '$' && !unicode.IsDigit(next) && !unicode.IsSpace(next) && next != '$' {
		if end, ok := inlineMath(s, i+1); ok {
			return end, true, true
		}
	}
	if unicode.IsDigit(next) && !wordRune(prev) && prev != '$' && prev != '\\' {
		for _, form := range []func(string, int) (int, bool){operatorFormula, tightFormula, spacedFormula} {
			if end, ok := form(s, i+1+size); ok {
				return end, true, true
			}
		}
	}
	if unicode.IsDigit(next) && prev != '\\' && prev != '$' {
		return i + 1, false, true
	}
	if prev >= 'A' && prev <= 'Z' {
		if unicode.IsDigit(next) {
			return i + 1, false, true
		}
		if after, _ := runeAt(s, i+1+size); unicode.IsSpace(next) && unicode.IsDigit(after) {
			return i + 1, false, true
		}
	}
	return 0, false, false
}

// displayMath matches $$...$$ at i: its body never holds a backtick, a blank line, or a bare $ before a digit.
func displayMath(s string, i int) (int, bool) {
	for j := i + 2; j < len(s); {
		if s[j] == '$' && j+1 < len(s) && s[j+1] == '$' {
			return j + 2, true
		}
		switch s[j] {
		case '$':
			if s[j-1] != '\\' {
				if next, _ := runeAt(s, j+1); unicode.IsDigit(next) {
					return 0, false
				}
			}
			j++
		case '\n':
			k := j + 1
			for k < len(s) && (s[k] == ' ' || s[k] == '\t' || s[k] == '>') {
				k++
			}
			if k == len(s) || s[k] == '\n' {
				return 0, false
			}
			j++
		case '`':
			return 0, false
		default:
			_, size := utf8.DecodeRuneInString(s[j:])
			j += size
		}
	}
	return 0, false
}

// inlineMath matches the body and closing dollar of $x$ starting at j: escapes or characters other than a backslash, newline, or dollar,
// ending in a non-space before a $ that no digit or dollar follows.
func inlineMath(s string, j int) (int, bool) {
	for units := 0; j < len(s); units++ {
		if units > 0 && s[j] == '$' {
			after, _ := runeAt(s, j+1)
			if !unicode.IsSpace(runeBefore(s, j)) && !unicode.IsDigit(after) && after != '$' {
				return j + 1, true
			}
			return 0, false
		}
		switch s[j] {
		case '\\':
			next, size := runeAt(s, j+1)
			if next == -1 || next == '\n' {
				return 0, false
			}
			j += 1 + size
		case '\n', '$':
			return 0, false
		default:
			_, size := utf8.DecodeRuneInString(s[j:])
			j += size
		}
	}
	return 0, false
}

// operators are the formula operators the dollar scan recognizes.
const operators = "-+*/^=<>"

// closesFormula reports whether a formula ends with a dollar at j that no word character or dollar follows.
func closesFormula(s string, j int) bool {
	after, _ := runeAt(s, j+1)
	return j < len(s) && s[j] == '$' && !wordRune(after) && after != '$'
}

// wordRun returns the end of the run of word characters, dots, and commas starting at j.
func wordRun(s string, j int) int {
	for j < len(s) {
		r, size := utf8.DecodeRuneInString(s[j:])
		if !wordRune(r) && r != '.' && r != ',' {
			break
		}
		j += size
	}
	return j
}

// letterRun returns the end of the ASCII letters starting at j.
func letterRun(s string, j int) int {
	for j < len(s) && isASCIILetter(s[j]) {
		j++
	}
	return j
}

// operatorFormula matches a digit-led formula with an operator or TeX command ($2+2$, $3\times4$), j being past the leading digit.
func operatorFormula(s string, j int) (int, bool) {
	j = wordRun(s, j)
	switch {
	case j < len(s) && strings.IndexByte(operators, s[j]) >= 0:
		j++
	case j+1 < len(s) && s[j] == '\\' && isASCIILetter(s[j+1]):
		j = letterRun(s, j+1)
	default:
		return 0, false
	}
	for j < len(s) {
		r, size := utf8.DecodeRuneInString(s[j:])
		switch {
		case wordRune(r) || strings.ContainsRune(".,(){}^_+*/=<>-", r):
			j += size
			continue
		case r == '\\' && j+1 < len(s) && isASCIILetter(s[j+1]):
			j = letterRun(s, j+1)
			continue
		}
		break
	}
	if strings.IndexByte(operators, s[j-1]) >= 0 || !closesFormula(s, j) {
		return 0, false
	}
	return j + 1, true
}

// tightFormula matches a digit-led formula closed tight like $4$, j being past the leading digit.
func tightFormula(s string, j int) (int, bool) {
	j = wordRun(s, j)
	if s[j-1] == '.' || s[j-1] == ',' || !closesFormula(s, j) {
		return 0, false
	}
	return j + 1, true
}

// spacedFormula matches a spaced digit-led formula such as $2x + 1$, $2\,x$, or $5! = 120$, j being past the leading digit: a symbol other
// than . , or ` or a TeX command must appear before the next dollar, letters appear only as one-letter variables, and the closing dollar
// is never followed by a digit, so an amount's dollar cannot close it.
func spacedFormula(s string, j int) (int, bool) {
	symbol := false
	for k := j; k < len(s) && s[k] != '$' && s[k] != '\n'; {
		r, size := utf8.DecodeRuneInString(s[k:])
		if !wordRune(r) && !unicode.IsSpace(r) && !strings.ContainsRune("$.,`", r) {
			symbol = true
			break
		}
		k += size
	}
	if !symbol {
		return 0, false
	}
	for j < len(s) {
		r, size := utf8.DecodeRuneInString(s[j:])
		next, nextSize := runeAt(s, j+size)
		switch {
		case r == '\\' && j+1 < len(s) && isASCIILetter(s[j+1]):
			j = letterRun(s, j+1)
			for j < len(s) && s[j] == '{' {
				k := j + 1
				for k < len(s) && !strings.ContainsRune("{}$\n\\", rune(s[k])) {
					k++
				}
				if k >= len(s) || s[k] != '}' {
					break
				}
				j = k + 1
			}
			continue
		case r == '\\' && next != -1 && !isASCIILetterRune(next) && !unicode.IsSpace(next) && next != '$':
			j += size + nextSize
			continue
		case letterRune(r) && !letterRune(next):
			j += size
			continue
		case r != '$' && r != '\n' && r != '\\' && r != '`' && !wordRune(r):
			j += size
			continue
		case unicode.IsDigit(r) || r == '_':
			j += size
			continue
		}
		break
	}
	last := runeBefore(s, j)
	if strings.ContainsRune(operators, last) || unicode.IsSpace(last) || j >= len(s) || s[j] != '$' {
		return 0, false
	}
	after, size := runeAt(s, j+1)
	if wordRune(after) || after == '$' {
		return 0, false
	}
	if beyond, _ := runeAt(s, j+1+size); unicode.IsSpace(after) && unicode.IsDigit(beyond) {
		return 0, false
	}
	return j + 1, true
}

// isASCIILetterRune reports whether r is an ASCII letter.
func isASCIILetterRune(r rune) bool { return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' }

// letterRune reports whether r is a word character other than a digit or underscore.
func letterRune(r rune) bool { return wordRune(r) && !unicode.IsDigit(r) && r != '_' }

// escapeCurrency escapes currency dollars for rich messages, keeping real math, code, and escaped dollars.
func escapeCurrency(text string) string {
	if !strings.Contains(text, "$") {
		return text
	}
	return outsideCode(text, func(prose string) string {
		if !strings.Contains(prose, "$") {
			return prose
		}
		var out strings.Builder
		last := 0
		for _, found := range dollars(prose) {
			if found.keep {
				continue
			}
			out.WriteString(prose[last:found.start])
			out.WriteString(`\$`)
			last = found.end
		}
		out.WriteString(prose[last:])
		return out.String()
	})
}

// normalizeRichLatex turns bare LaTeX macros in rich-message prose into Unicode, keeping code, \(...\) and \[...\] math, and every dollar
// span the currency escape keeps as math verbatim for the client to typeset.
func normalizeRichLatex(text string) string {
	if !strings.Contains(text, `\`) {
		return text
	}
	return outsideCode(text, func(prose string) string {
		if !strings.Contains(prose, `\`) {
			return prose
		}
		var kept []span
		for _, found := range dollars(prose) {
			if found.keep {
				kept = append(kept, span{found.start, found.end})
			}
		}
		for _, found := range bracketMath().FindAllStringIndex(prose, -1) {
			kept = append(kept, span{found[0], found[1]})
		}
		sort.Slice(kept, func(i, j int) bool {
			return kept[i].start < kept[j].start || kept[i].start == kept[j].start && kept[i].end < kept[j].end
		})
		return macrosOutside(prose, kept)
	})
}
