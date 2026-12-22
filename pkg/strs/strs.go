// Package strs provides shared string, formatting, truncation, and collection helpers.
// Truncation helpers exist for external system limits, context budgets, and log fields, not for display text.
package strs

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Head returns the first n runes of s without modifying bytes, for external limits, context budgets, or log fields.
func Head(s string, n int) string {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}

// Tail returns the last n runes of s without modifying bytes, for external limits, context budgets, or log fields.
func Tail(s string, n int) string {
	i := len(s)
	for ; n > 0 && i > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

// Line collapses whitespace runs in text to single spaces and trims both ends.
func Line(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// Last returns the last non-blank line of text, trimmed, or "" if all lines are blank.
func Last(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// Opening returns the first sentence of text on a single line, or the full line if there is no trailing sentence.
func Opening(text string) string {
	text = Line(text)
	for i := 0; i+2 < len(text); i++ {
		if strings.IndexByte(".!?", text[i]) >= 0 && text[i+1] == ' ' {
			return text[:i+1]
		}
	}
	return text
}

// Clip returns the first n runes of s, appending "..." if s was longer, for external limits, context budgets, or log fields.
func Clip(s string, n int) string {
	if head := Head(s, n); len(head) < len(s) {
		return head + "..."
	}
	return s
}

// Fit truncates s to at most n runes, trimming trailing whitespace before appending tail if s exceeds n.
func Fit(s string, n int, tail string) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	keep := n - utf8.RuneCountInString(tail)
	if keep <= 0 {
		return Head(tail, n)
	}
	return strings.TrimRightFunc(Head(s, keep), unicode.IsSpace) + tail
}

// Middle retains head leading runes and tail trailing runes when text exceeds head+tail runes, inserting mark(omitted, total) between them.
func Middle(text string, head, tail int, mark func(omitted, total int) string) string {
	total := utf8.RuneCountInString(text)
	if total <= head+tail {
		return text
	}
	return Head(text, head) + mark(total-head-tail, total) + Tail(text, tail)
}

// Filled returns the first trimmed non-empty string in texts, or "" if all are blank.
func Filled(texts ...string) string {
	for _, text := range texts {
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
	}
	return ""
}

// Sentence trims text and appends a period unless it already ends with ".", "!", or "?".
func Sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasSuffix(text, ".") || strings.HasSuffix(text, "!") || strings.HasSuffix(text, "?") {
		return text
	}
	return text + "."
}

// Full returns text trimmed, capitalized, and terminated as a sentence.
func Full(text string) string {
	return Capital(Sentence(text))
}

// Capital uppercases the first rune of text unless the first word is "icebath" or already contains uppercase letters.
func Capital(text string) string {
	word, _, _ := strings.Cut(text, " ")
	first, size := utf8.DecodeRuneInString(word)
	if size == 0 || strings.HasPrefix(word, "icebath") || strings.ToLower(word[size:]) != word[size:] {
		return text
	}
	return string(unicode.ToUpper(first)) + text[size:]
}

// Lower lowercases the first rune of text unless the first word already contains other uppercase letters (such as MCP or iOS).
func Lower(text string) string {
	word, _, _ := strings.Cut(text, " ")
	first, size := utf8.DecodeRuneInString(word)
	if size == 0 || strings.ToLower(word[size:]) != word[size:] {
		return text
	}
	return string(unicode.ToLower(first)) + text[size:]
}

// OnOff returns "On" when on is true and "Off" otherwise.
func OnOff(on bool) string {
	if on {
		return "On"
	}
	return "Off"
}

// Toggle reads the switch word of a slash command against the current state now: an empty word or "toggle" flips now, "on", "yes",
// "true" and "show" turn it on, "off", "no", "false" and "hide" turn it off, case and surrounding space aside. Any other word keeps now
// and reports false.
func Toggle(word string, now bool) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(word)) {
	case "", "toggle":
		return !now, true
	case "on", "yes", "true", "show":
		return true, true
	case "off", "no", "false", "hide":
		return false, true
	}
	return now, false
}

// And joins items with commas and a final "and".
func And(items []string) string { return joined(items, "and") }

// Or joins items with commas and a final "or".
func Or(items []string) string { return joined(items, "or") }

// AndMore formats up to parts items with And, collapsing remaining items into "and N more" when len(items) > parts.
func AndMore(items []string, parts int) string {
	if len(items) <= parts || parts < 2 {
		return And(items)
	}
	return strings.Join(items[:parts-1], ", ") + " and " + Number(float64(len(items)-parts+1)) + " more"
}

// joined joins items with commas and word before the final item.
func joined(items []string, word string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " " + word + " " + items[len(items)-1]
}

// Thousands formats an integer with comma thousands separators.
func Thousands[T ~int | ~int8 | ~int16 | ~int32 | ~int64 | ~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64](n T) string {
	digits := strconv.FormatInt(int64(n), 10)
	if n > 0 {
		digits = strconv.FormatUint(uint64(n), 10)
	}
	sign := ""
	if rest, ok := strings.CutPrefix(digits, "-"); ok {
		sign, digits = "-", rest
	}
	var b strings.Builder
	b.WriteString(sign)
	for i := range len(digits) {
		if i > 0 && (len(digits)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(digits[i])
	}
	return b.String()
}

// Set returns a boolean lookup set containing items.
func Set(items ...string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

// Unique returns a non-nil slice of items with duplicates removed in first-seen order.
func Unique(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// Random returns hex-encoded output for n random bytes.
func Random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Token returns unpadded URL-safe base64 for n random bytes.
func Token(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Deref returns *p, or "" if p is nil.
func Deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// Nullable returns nil when text is empty so JSON encodes it as null.
func Nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// First returns the first element of items, or "" if empty.
func First(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[0]
}

// List returns values, or an empty non-nil slice if values is nil so JSON encodes [].
func List(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
