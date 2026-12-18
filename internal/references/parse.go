package references

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Quote characters supported around reference values on a single line.
const quotes = "`\"'"

// Sentence punctuation trimmed from the end of unquoted reference values.
const trailing = ",.;!?"

// opener returns the opening delimiter of closer and reports whether closer is a closing delimiter stripped from unquoted values when
// unmatched, e.g. (see @file:main.go).
func opener(closer byte) (byte, bool) {
	switch closer {
	case ')':
		return '(', true
	case ']':
		return '[', true
	case '}':
		return '{', true
	}
	return 0, false
}

// Parse extracts @ references matching known prefixes from text in order of appearance.
// Bare prefixes take the form @name; parameterized prefixes take @name:value (quoted on one line
// or unquoted with optional backslash-escaped spaces and :start or :start-end line ranges).
// An '@' immediately preceded by a letter, digit, underscore, or '/' does not start a reference.
func Parse(text string, known map[string]Prefix) []Reference {
	var out []Reference
	for i := 0; i < len(text); i++ {
		if text[i] != '@' || !opens(text, i) {
			continue
		}
		ref, ok := parseAt(text, i, known)
		if !ok {
			continue
		}
		out = append(out, ref)
		i = ref.Ends - 1
	}
	return out
}

// opens reports whether an '@' at index at can begin a reference.
func opens(text string, at int) bool {
	if at == 0 {
		return true
	}
	before, _ := utf8.DecodeLastRuneInString(text[:at])
	return !word(before) && before != '/'
}

// word reports whether r is a letter, digit, or underscore.
func word(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// parseAt parses the reference starting at index at, or returns false if no known prefix matches.
func parseAt(text string, at int, known map[string]Prefix) (Reference, bool) {
	end := at + 1
	if end >= len(text) || !isLetter(text[end]) {
		return Reference{}, false
	}
	for end < len(text) && (isLetter(text[end]) || text[end] >= '0' && text[end] <= '9' || text[end] == '_' || text[end] == '-') {
		end++
	}
	name := strings.ToLower(text[at+1 : end])
	prefix, ok := known[name]
	if !ok || prefix.Bare {
		// Match the longest bare prefix that ends at a non-word boundary (so @diff-only still matches @diff).
		longest := ""
		for _, candidate := range known {
			if candidate.Bare && len(candidate.Name) > len(longest) && strings.HasPrefix(name, candidate.Name) &&
				bareEnd(text, at+1+len(candidate.Name)) {
				longest = candidate.Name
			}
		}
		if longest == "" {
			return Reference{}, false
		}
		ends := at + 1 + len(longest)
		return Reference{Raw: text[at:ends], Kind: longest, At: at, Ends: ends}, true
	}
	if end >= len(text) || text[end] != ':' {
		return Reference{}, false
	}
	start := end + 1
	if start < len(text) && strings.IndexByte(quotes, text[start]) >= 0 {
		if ref, ok := quoted(text, at, start, prefix); ok {
			return ref, true
		}
	}
	return bare(text, at, start, prefix)
}

// isLetter reports whether c is an ASCII letter.
func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// bareEnd reports whether a bare prefix ends cleanly at index at.
func bareEnd(text string, at int) bool {
	if at >= len(text) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(text[at:])
	return !word(next)
}

// quoted reads a quoted reference value and optional trailing line range.
func quoted(text string, at, start int, prefix Prefix) (Reference, bool) {
	mark := text[start]
	closing := strings.IndexByte(text[start+1:], mark)
	if closing <= 0 {
		return Reference{}, false
	}
	value := text[start+1 : start+1+closing]
	if strings.ContainsAny(value, "\r\n") {
		return Reference{}, false
	}
	end := start + 1 + closing + 1
	ref := Reference{Kind: prefix.Name, Target: value, At: at}
	if prefix.Lines {
		if first, last, size := lineRange(text[end:]); size > 0 {
			ref.Start, ref.End = first, last
			end += size
		}
	}
	ref.Raw, ref.Ends = text[at:end], end
	return ref, true
}

// bare reads an unquoted reference value up to whitespace, handling escaped spaces, trailing punctuation, and optional line ranges.
func bare(text string, at, start int, prefix Prefix) (Reference, bool) {
	var value strings.Builder
	end := start
	for end < len(text) {
		r, size := utf8.DecodeRuneInString(text[end:])
		if r == '\\' && end+1 < len(text) && (text[end+1] == ' ' || text[end+1] == '\t') {
			value.WriteByte(text[end+1])
			end += 2
			continue
		}
		if unicode.IsSpace(r) {
			break
		}
		value.WriteString(text[end : end+size])
		end += size
	}
	written := value.String()
	kept := strings.TrimRight(written, trailing)
	for len(kept) > 0 {
		last := kept[len(kept)-1]
		open, closing := opener(last)
		if !closing || strings.Count(kept, string(last)) <= strings.Count(kept, string(open)) {
			break
		}
		kept = strings.TrimRight(kept[:len(kept)-1], trailing)
	}
	end -= len(written) - len(kept)
	if kept == "" {
		return Reference{}, false
	}
	ref := Reference{Kind: prefix.Name, Target: kept, At: at, Raw: text[at:end], Ends: end}
	if prefix.Lines {
		if colon := strings.LastIndexByte(kept, ':'); colon > 0 {
			if first, last, size := lineRange(kept[colon:]); size == len(kept)-colon {
				ref.Target, ref.Start, ref.End = kept[:colon], first, last
			}
		}
	}
	return ref, true
}

// lineRange parses a leading :start or :start-end suffix, returning start, end, and consumed byte length.
func lineRange(text string) (int, int, int) {
	if !strings.HasPrefix(text, ":") {
		return 0, 0, 0
	}
	first, size := digits(text[1:])
	if size == 0 || first < 1 {
		return 0, 0, 0
	}
	taken := 1 + size
	last := first
	if rest := text[taken:]; strings.HasPrefix(rest, "-") {
		if n, more := digits(rest[1:]); more > 0 {
			last, taken = n, taken+1+more
		}
	}
	return first, last, taken
}

// digits parses a leading decimal integer and returns its value and byte length.
func digits(text string) (int, int) {
	size := 0
	for size < len(text) && text[size] >= '0' && text[size] <= '9' {
		size++
	}
	if size == 0 {
		return 0, 0
	}
	n, err := strconv.Atoi(text[:size])
	if err != nil {
		return 0, 0
	}
	return n, size
}
