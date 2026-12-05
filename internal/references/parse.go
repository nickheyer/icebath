package references

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Marks a value may be quoted between, the same one on both sides, on one line
const quotes = "`\"'"

// Punctuation a sentence puts after a reference, which a bare value does not end with
const trailing = ",.;!?"

// Closers a bare value drops from its end while it holds more of them than of what opens them, as in (see @file:main.go)
var openers = map[byte]byte{')': '(', ']': '[', '}': '{'}

// The references of the text by the prefixes known, in the order written. A bare prefix is written @name, any other @name:value, its value
// a quoted text on one line or the run of what is no space, a space after a backslash taken into it; an @ right after a letter, a digit,
// an underscore or a slash starts none, as in an address or a path. A prefix that takes a line range ends its value with :start or
// :start-end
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

// Whether an @ at the place can start a reference: first in the text, or after something other than a letter, a digit, an underscore or a
// slash
func opens(text string, at int) bool {
	if at == 0 {
		return true
	}
	before, _ := utf8.DecodeLastRuneInString(text[:at])
	return !word(before) && before != '/'
}

// A letter, a digit or an underscore
func word(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// The reference starting at the @ of the place, false when none of the known prefixes starts there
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
		// A bare prefix ends where no letter, digit or underscore follows, so @diff-only still reads @diff. The longest that does wins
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

// An ASCII letter
func isLetter(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// Whether a bare prefix ends at the place: the text ends there or what follows is no letter, digit or underscore
func bareEnd(text string, at int) bool {
	if at >= len(text) {
		return true
	}
	next, _ := utf8.DecodeRuneInString(text[at:])
	return !word(next)
}

// quoted reads a quoted value at the position, and the line range after it for a prefix that accepts line ranges. It returns false when
// the quote does not close on its line or the value is empty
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

// bare reads an unquoted value at the position: the characters up to a space, with a backslash-escaped space included, and without
// trailing sentence punctuation. A prefix that accepts line ranges also reads the range at its end. It returns false when the value is
// empty without that punctuation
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
		opener, closer := openers[last]
		if !closer || strings.Count(kept, string(last)) <= strings.Count(kept, string(opener)) {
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

// The line range a text starts with, :start or :start-end, its first and last line and the bytes it takes; 0 bytes when it starts with none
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

// The number the text starts with and the bytes it takes, 0 bytes for none or for one too large to be a line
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
