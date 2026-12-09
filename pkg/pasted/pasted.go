// Package pasted keeps the rules for text pasted into a typed message. A long paste folds into a chip: the typed message shows a short
// label where the paste went, and the message goes out with every label replaced by the text it stands for. This package decides when
// a paste folds, writes each label, reads the pastes back out of a sent message, and gives the default folder for pasted images. It
// draws nothing, so a server and every client read the pastes in a message the same way.
package pasted

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// DefaultFoldLines and DefaultFoldCharacters are the line and character counts at which a paste folds into a chip when no setting gives
// other counts, the same as alpha.
const (
	DefaultFoldLines      = 5
	DefaultFoldCharacters = 2000
)

// foldWhole is the character limit for a paste to appear in full in its chip, next to the line count. The chip for a longer paste shows
// only the counts.
const foldWhole = 48

// labelPattern matches a chip label that Label writes: the brackets around the line count, and a number after the count when two pastes
// would otherwise get the same label. The text before and after the count is optional and matched as short as possible, so a match ends
// at the first ]] after the count and never runs into the next label.
var labelPattern = regexp.MustCompile(`\[\[ (?:[^\n]*? )??\[[0-9][0-9.]*[kM]? lines?(?: · [0-9]+ characters?)?(?: #[0-9]+)?\](?: [^\n]*?)?? \]\]`)

// Folded is one paste in a sent message: Label is the chip label in the message as typed, and Text is the pasted text behind that label.
type Folded struct {
	Label, Text string
}

// Clean returns pasted text with the line breaks at its end removed. A paste of nothing but line breaks comes back unchanged.
func Clean(text string) string {
	if strings.Trim(text, "\n") == "" {
		return text
	}
	return strings.TrimRight(text, "\n")
}

// Folds reports whether a paste of text folds into a chip: it has at least lines lines or at least chars characters. A limit of 0 is
// ignored.
func Folds(text string, lines, chars int) bool {
	count := strings.Count(text, "\n") + 1
	return (lines > 0 && count >= lines) || (chars > 0 && utf8.RuneCountInString(text) >= chars)
}

// Label returns the chip label for a paste of text. A short paste shows its text on one line before the line count, as in
// [[ one two three four five [5 lines] ]]. A longer paste, or one of only white space, shows the counts alone, as in
// [[ [12 lines · 840 characters] ]]. A number n above 1 goes after the counts, as in [[ [5 lines · 105 characters #2] ]], and tells
// the label apart from another paste that would read the same. A label never shows part of a paste, and its exact character count lets
// Unfolded find each paste in a sent message.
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

// Expand returns text with every label from pastes replaced by its paste, in one pass, so a paste that contains a label is never
// expanded again. A label that is missing from pastes stays unchanged.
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

// Unfolded reads the pastes back out of a message sent with its chips expanded. The message as typed is shown, and the message as it
// went out is sent. Each run of text between two labels in shown is found in sent in order, and the text between those runs is a paste,
// taken only where its own label matches it. Unfolded returns false when sent does not match shown with the pastes put back, or when
// shown has no paste label.
func Unfolded(shown, sent string) ([]Folded, bool) {
	at := labelPattern.FindAllStringIndex(shown, -1)
	if len(at) == 0 {
		return nil, false
	}
	// The text before, between and after the labels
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
		// A label with a character count takes exactly that many characters, and the text after the label must follow them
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
		// The last paste runs up to the text after the last label
		if i == len(at)-1 {
			paste := sent[rest:end]
			if !reads(label, paste) {
				return nil, false
			}
			out = append(out, Folded{Label: label, Text: paste})
			break
		}
		// Any other paste ends at the first place where the text after its label begins and the label matches the text up to there.
		// Lines are counted while the places are tried, so a place where the line count differs from the count in the label is skipped
		// without writing a label for all the text before it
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

// Fallback returns the folder in the system's temporary folder where pasted images are kept when a client does not choose a folder for
// them.
func Fallback() string {
	return filepath.Join(os.TempDir(), "icebath-attached")
}

// compact writes a count in a few characters: thousands as k and millions as M, with one decimal place unless that place is zero.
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

// shortLine returns text on one line, with each run of white space made a single space and every ]] broken apart so a label never
// contains one. It also reports whether that line is short enough for a chip to show in full.
func shortLine(text string) (string, bool) {
	one := strings.ReplaceAll(strings.Join(strings.Fields(text), " "), "]]", "] ]")
	return one, utf8.RuneCountInString(one) <= foldWhole
}

// reads reports whether label is the chip label for a paste of text, under any number that tells two such labels apart.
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

// labelChars returns the character count that a long paste's label gives, and false when the label shows the whole paste. It reads
// only the last bracket in the label, where Label puts the counts after any text, so a short paste that quotes a long paste's label is
// never taken for a long paste.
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
