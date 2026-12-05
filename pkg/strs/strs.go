// Package strs has the text helpers that every part of icebath shares: sentences, numbers, sizes and lengths of time in words, first filled
// values, sets, random tokens, and cuts by characters for the limits of other systems. Text that a person reads in icebath is never cut:
// a screen wraps it, or leaves a piece out whole where the full text is one step away.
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

// Head returns the first n characters of a text, its bytes unchanged. It serves a hard limit of another system, such as a platform's
// message or field length, the model's context budget, or a log field. It never shortens text that a person reads in icebath.
func Head(s string, n int) string {
	i := 0
	for ; n > 0 && i < len(s); n-- {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i]
}

// Tail returns the last n characters of a text, its bytes unchanged. It serves a hard limit of another system, the model's context budget,
// or a log field, such as the end of a long output that a tool result keeps. It never shortens text that a person reads in icebath.
func Tail(s string, n int) string {
	i := len(s)
	for ; n > 0 && i > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

// Text on one line: every run of spaces and line breaks in it one space, none at its ends
func Line(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// Last line of a text that is not blank, trimmed, such as what a program printed last. Empty when every line is blank
func Last(text string) string {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// First sentence of a text, on one line: the text up to the first mark that ends a sentence with more after it, such as what a refusal says
// before what it tells the agent to do. The whole line when it has one sentence
func Opening(text string) string {
	text = Line(text)
	for i := 0; i+2 < len(text); i++ {
		if strings.IndexByte(".!?", text[i]) >= 0 && text[i+1] == ' ' {
			return text[:i+1]
		}
	}
	return text
}

// Clip returns the first n characters of a text, with three periods after them when the text was longer. It serves a hard limit of another
// system, such as a platform's message length, the model's context budget, or a log field. It never shortens text that a person reads in
// icebath.
func Clip(s string, n int) string {
	if head := Head(s, n); len(head) < len(s) {
		return head + "..."
	}
	return s
}

// Fit returns a text in at most n characters: a longer text cut, the spaces the cut leaves at its end trimmed, and tail, such as three
// periods, ending it within the n. It serves a hard limit of another system, such as a title field's length on a chat platform, the model's
// context budget, or a log field. It never shortens text that a person reads in icebath.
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

// Middle returns a text with head characters of its start and tail characters of its end once it is longer than both, and between them the
// mark that mark makes of how many characters were left out of how many. It serves the model's context budget, such as the middle of a long
// output that a tool result leaves out with a notice to the model, a hard limit of another system, or a log field. It never shortens text
// that a person reads in icebath.
func Middle(text string, head, tail int, mark func(omitted, total int) string) string {
	total := utf8.RuneCountInString(text)
	if total <= head+tail {
		return text
	}
	return Head(text, head) + mark(total-head-tail, total) + Tail(text, tail)
}

// First of the texts that is not blank, trimmed. Empty when every one is
func Filled(texts ...string) string {
	for _, text := range texts {
		if text = strings.TrimSpace(text); text != "" {
			return text
		}
	}
	return ""
}

// Text that ends as a sentence: trimmed, with a period added when it ends in no mark of its own. Empty for none
func Sentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || strings.HasSuffix(text, ".") || strings.HasSuffix(text, "!") || strings.HasSuffix(text, "?") {
		return text
	}
	return text + "."
}

// Text as a sentence of its own: trimmed, its first letter a capital as Capital gives it, and an end mark as Sentence gives it. Empty for
// none
func Full(text string) string {
	return Capital(Sentence(text))
}

// Text that starts a sentence: its first letter a capital, unless its first word is a name that keeps its own case, such as icebath or
// openWakeWord
func Capital(text string) string {
	word, _, _ := strings.Cut(text, " ")
	first, size := utf8.DecodeRuneInString(word)
	if size == 0 || strings.HasPrefix(word, "icebath") || strings.ToLower(word[size:]) != word[size:] {
		return text
	}
	return string(unicode.ToUpper(first)) + text[size:]
}

// Text that reads inside a sentence: its first letter in lower case, unless its first word is an acronym or a name with capitals of its own,
// such as MCP or iOS
func Lower(text string) string {
	word, _, _ := strings.Cut(text, " ")
	first, size := utf8.DecodeRuneInString(word)
	if size == 0 || strings.ToLower(word[size:]) != word[size:] {
		return text
	}
	return string(unicode.ToLower(first)) + text[size:]
}

// Word of a switch: On or Off
func OnOff(on bool) string {
	if on {
		return "On"
	}
	return "Off"
}

// Items as a user lists them, the last after "and": a, b and c
func And(items []string) string { return joined(items, "and") }

// Items as a user lists them, the last after "or": a, b or c
func Or(items []string) string { return joined(items, "or") }

// AndMore lists items in at most the parts given: all of them when they fit, otherwise the first ones and how many more, such as a, b and 6
// more. It serves the model's context budget, such as a tool result that names the first files it touched, and never shortens a list that
// a person reads in icebath.
func AndMore(items []string, parts int) string {
	if len(items) <= parts || parts < 2 {
		return And(items)
	}
	return strings.Join(items[:parts-1], ", ") + " and " + Number(float64(len(items)-parts+1)) + " more"
}

// Items joined by commas, the last after the word
func joined(items []string, word string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " " + word + " " + items[len(items)-1]
}

// Whole number with commas between its thousands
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

// Set of the items
func Set(items ...string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

// Items without their repeats, each where it first came, never nil
func Unique(items []string) []string {
	out := make([]string, 0, len(items))
	for _, item := range items {
		if !slices.Contains(out, item) {
			out = append(out, item)
		}
	}
	return out
}

// Hex digits of n random bytes
func Random(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// N random bytes as unpadded URL safe base64, the shape of a state, verifier or token handed out
func Token(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Text a pointer holds, empty for nil
func Deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// Text as a value JSON writes as null when it is empty
func Nullable(text string) any {
	if text == "" {
		return nil
	}
	return text
}

// First of the items, empty when there are none
func First(items []string) string {
	if len(items) == 0 {
		return ""
	}
	return items[0]
}

// The list, empty rather than nil so JSON writes it as [] and not null
func List(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
