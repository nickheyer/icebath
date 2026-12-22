// Package pasted holds the wire form of a paste a client folds into a label: the label that stands for the pasted text in
// SendRequest.shown, the expansion a client sends as SendRequest.text, the server's recovery of each paste from the two, and the
// cleaning the server applies to every text a client sends.
//
// A client in any language folds a paste the same way. It writes Label(paste, n) in the message the person sees, with n above 1 only
// when two pastes of the message would otherwise read the same, sends that message as shown, and sends as text the same message with
// every label replaced by its paste in one pass from the left (Expand), so a paste that itself holds a label stays as it is. Whether
// and when to fold a paste is the client's own choice. The server keeps shown with the message in the session's transcript
// (Message.shown) and titles the session from the pair through Unfolded, which takes a pair that does not match for a message with no
// folded paste.
package pasted

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

// foldWhole is the maximum single-line length written inline inside a label.
const foldWhole = 48

// maxLabels caps how many paste labels Unfolded matches in one message.
const maxLabels = 256

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// labelPattern matches labels produced by Label, matching as short as possible to end at the first "]]". It is compiled on first
// use.
var labelPattern = lazyRegexp(`\[\[ (?:[^\n]*? )??\[[0-9][0-9.]*[kM]? lines?(?: · [0-9]+ characters?)?(?: #[0-9]+)?\](?: [^\n]*?)?? \]\]`)

// Folded pairs a label in the typed message with the original pasted text.
type Folded struct {
	Label, Text string
}

// Label formats the label that stands for text in a message, with a short single line inline or the line and character counts, and a
// "#n" suffix when n is above 1 so two pastes that read alike differ. It is for a client program, which writes it in place of a paste
// it folds, and Unfolded recognizes only labels of exactly this form.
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

// Expand replaces each label in text with its pasted text in a single pass from the left, so a label inside a pasted text stays as it
// is. It is for a client program: the message it sends as SendRequest.text is Expand of the message it sends as SendRequest.shown.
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

// Unfolded recovers the Folded pastes from shown (the typed message with labels) and sent (the expanded message), returning false if
// they do not match or if shown contains no paste labels.
func Unfolded(shown, sent string) ([]Folded, bool) {
	at := labelPattern().FindAllStringIndex(shown, maxLabels+1)
	if len(at) == 0 || len(at) > maxLabels {
		return nil, false
	}
	// Literal text segments before, between, and after labels.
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
	out := make([]Folded, len(at))
	failed := map[[2]int]bool{}
	var match func(i, cur int) bool
	match = func(i, cur int) bool {
		if i == len(at) {
			return cur == end
		}
		state := [2]int{i, cur}
		if failed[state] {
			return false
		}
		label := shown[at[i][0]:at[i][1]]
		next := ""
		if i < len(at)-1 {
			next = parts[i+1]
		}
		// Long-paste labels include an exact character count.
		if n, counted := labelChars(label); counted {
			k := cur
			for range n {
				if k >= end {
					failed[state] = true
					return false
				}
				_, size := utf8.DecodeRuneInString(sent[k:end])
				k += size
			}
			paste := sent[cur:k]
			if !reads(label, paste) || k+len(next) > end || sent[k:k+len(next)] != next || (i == len(at)-1 && k != end) {
				failed[state] = true
				return false
			}
			out[i] = Folded{Label: label, Text: paste}
			if match(i+1, k+len(next)) {
				return true
			}
			failed[state] = true
			return false
		}
		// The final paste extends to the trailing literal text.
		if i == len(at)-1 {
			paste := sent[cur:end]
			if !reads(label, paste) {
				failed[state] = true
				return false
			}
			out[i] = Folded{Label: label, Text: paste}
			return true
		}
		// Match intermediate short pastes up to the next literal segment with rune-safe advancement and backtracking.
		lines, counted := 1, cur
		for from := cur; from <= end; {
			k := strings.Index(sent[from:end], next)
			if k < 0 {
				break
			}
			pos := from + k
			lines += strings.Count(sent[counted:pos], "\n")
			counted = pos
			if pos+len(next) <= end {
				if paste := sent[cur:pos]; strings.Contains(label, "["+compact(lines)+" line") && reads(label, paste) {
					out[i] = Folded{Label: label, Text: paste}
					if match(i+1, pos+len(next)) {
						return true
					}
				}
			}
			if pos >= end {
				break
			}
			_, w := utf8.DecodeRuneInString(sent[pos:end])
			from = pos + max(w, 1)
		}
		failed[state] = true
		return false
	}
	if !match(0, rest) {
		return nil, false
	}
	return out, true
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
