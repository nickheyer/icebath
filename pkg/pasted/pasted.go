// Package pasted handles folding long text pastes into inline chip labels, expanding them back, and recovering folded pastes from sent
// messages.
package pasted

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DefaultFoldLines and DefaultFoldCharacters are the default thresholds for folding a paste into a chip.
const (
	DefaultFoldLines      = 5
	DefaultFoldCharacters = 2000
)

// foldWhole is the maximum single-line length shown inline inside a chip label.
const foldWhole = 48

// labelPattern matches chip labels produced by Label, matching as short as possible to end at the first "]]".
var labelPattern = regexp.MustCompile(`\[\[ (?:[^\n]*? )??\[[0-9][0-9.]*[kM]? lines?(?: · [0-9]+ characters?)?(?: #[0-9]+)?\](?: [^\n]*?)?? \]\]`)

// Folded pairs a chip label in the typed message with the original pasted text.
type Folded struct {
	Label, Text string
}

// Clean strips trailing newlines from text unless the entire paste consists of newlines.
func Clean(text string) string {
	if strings.Trim(text, "\n") == "" {
		return text
	}
	return strings.TrimRight(text, "\n")
}

// Folds reports whether text meets or exceeds the line or character threshold (ignoring thresholds <= 0).
func Folds(text string, lines, chars int) bool {
	count := strings.Count(text, "\n") + 1
	return (lines > 0 && count >= lines) || (chars > 0 && utf8.RuneCountInString(text) >= chars)
}

// Label formats a chip label for text, showing short text inline or line/character counts with an optional #n suffix for disambiguation.
func Label(text string, n int) string {
	lines := strings.Count(text, "\n") + 1
	count := "[" + compact(lines) + " line"
	if lines != 1 {
		count += "s"
	}
	one, short := shortLine(text)
	short = short && one != ""
	if !short {
		chars := utf8.RuneCountInString(text)
		count += " · " + strconv.Itoa(chars) + " character"
		if chars != 1 {
			count += "s"
		}
	}
	if n > 1 {
		count += " #" + strconv.Itoa(n)
	}
	count += "]"
	if short {
		return "[[ " + one + " " + count + " ]]"
	}
	return "[[ " + count + " ]]"
}

// Expand replaces each chip label in text with its pasted text in a single pass.
func Expand(text string, pastes []Folded) string {
	var pairs []string
	for _, paste := range pastes {
		if paste.Label != "" {
			pairs = append(pairs, paste.Label, paste.Text)
		}
	}
	if len(pairs) == 0 {
		return text
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// Unfolded recovers the Folded pastes from shown (typed message with chips) and sent (expanded message), returning false if they do not
// match or if shown contains no paste labels.
func Unfolded(shown, sent string) ([]Folded, bool) {
	at := labelPattern.FindAllStringIndex(shown, -1)
	if len(at) == 0 {
		return nil, false
	}
	// Literal text segments before, between, and after chip labels.
	parts := make([]string, 0, len(at)+1)
	from := 0
	for _, span := range at {
		parts = append(parts, shown[from:span[0]])
		from = span[1]
	}
	parts = append(parts, shown[from:])
	if !strings.HasPrefix(sent, parts[0]) || !strings.HasSuffix(sent, parts[len(parts)-1]) {
		return nil, false
	}
	rest, end := len(parts[0]), len(sent)-len(parts[len(parts)-1])
	if end < rest {
		return nil, false
	}
	var out []Folded
	for i, span := range at {
		label := shown[span[0]:span[1]]
		// Long-paste labels include an exact character count.
		if n, counted := labelChars(label); counted {
			k := rest
			for range n {
				if k >= end {
					return nil, false
				}
				_, size := utf8.DecodeRuneInString(sent[k:end])
				k += size
			}
			paste, next := sent[rest:k], ""
			if i < len(at)-1 {
				next = parts[i+1]
			}
			if !reads(label, paste) || !strings.HasPrefix(sent[k:], next) || i == len(at)-1 && k != end {
				return nil, false
			}
			out = append(out, Folded{Label: label, Text: paste})
			rest = k + len(next)
			continue
		}
		// The final paste extends to the trailing literal text.
		if i == len(at)-1 {
			paste := sent[rest:end]
			if !reads(label, paste) {
				return nil, false
			}
			out = append(out, Folded{Label: label, Text: paste})
			break
		}
		// Match intermediate short pastes up to the next literal segment where line count and label match.
		next, found := parts[i+1], false
		lines, counted := 1, rest
		for from := rest; from <= end; {
			k := strings.Index(sent[from:end], next)
			if k < 0 {
				break
			}
			lines += strings.Count(sent[counted:from+k], "\n")
			counted = from + k
			if paste := sent[rest : from+k]; strings.Contains(label, "["+compact(lines)+" line") && reads(label, paste) {
				out = append(out, Folded{Label: label, Text: paste})
				rest, found = from+k+len(next), true
				break
			}
			from += k + 1
		}
		if !found {
			return nil, false
		}
	}
	return out, true
}

// Fallback returns the default temporary directory for pasted images.
func Fallback() string {
	return filepath.Join(os.TempDir(), "icebath-attached")
}

// compact formats large counts using k and M suffixes.
func compact(n int) string {
	scaled := func(v float64, suffix string) string {
		return strings.TrimSuffix(strconv.FormatFloat(v, 'f', 1, 64), ".0") + suffix
	}
	switch {
	case n >= 999_950:
		return scaled(float64(n)/1_000_000, "M")
	case n >= 1000:
		return scaled(float64(n)/1000, "k")
	}
	return strconv.Itoa(n)
}

// shortLine collapses whitespace to single spaces, breaks "]]" tokens, and reports whether the line fits within foldWhole.
func shortLine(text string) (string, bool) {
	one := strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "]]", "] ]")
	return one, utf8.RuneCountInString(one) <= foldWhole
}

// reads reports whether label matches Label(text, n) for any disambiguation index.
func reads(label, text string) bool {
	if label == Label(text, 0) {
		return true
	}
	if i := strings.LastIndex(label, " #"); i >= 0 {
		if j := strings.IndexByte(label[i:], ']'); j >= 0 {
			n, err := strconv.Atoi(label[i+2 : i+j])
			return err == nil && label == Label(text, n)
		}
	}
	return false
}

// labelChars extracts the character count from a long-paste label, returning false for inline labels.
func labelChars(label string) (int, bool) {
	_, rest, ok := strings.Cut(label[strings.LastIndexByte(label, '[')+1:], " · ")
	if !ok {
		return 0, false
	}
	digits, _, ok := strings.Cut(rest, " character")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(digits)
	return n, err == nil
}
