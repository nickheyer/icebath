package credential

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/tools/redact"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The listing mask: what a list of settings shows in place of a secret, which every writer puts back to the value kept and never stores
const Hidden = "••••••••"

var (
	// A key as a display shortens it: at most eight characters, three dots or the ellipsis character, then its last four characters or
	// none, such as sk-p...7890, sk-pro...WXYZ or a hand cut sk-...
	shortened = regexp.MustCompile(`^\S{0,8}(?:\.\.\.|\x{2026})(?:\S{4})?$`)
	// Three stars or more and at most four characters after them, such as *** or ****WXYZ once a vendor prefix is cut
	starred = regexp.MustCompile(`^\*{3,}\S{0,4}$`)
	// What the redactor keeps in front of the part it masks: the id of a Telegram bot with its colon, or a vendor prefix such as sk- or xoxb-
	prefixed = regexp.MustCompile(`^(?:\p{Nd}+:|[A-Za-z][A-Za-z0-9]{0,7}[-_])`)
)

// Words that are a mask whole, in any case
var markerWords = []string{"[redacted]", "<redacted>", "(redacted)", "redacted", "[redaction-unverified]"}

// Starts of the markers the redactor puts in place of a secret, in any case, such as «redacted:sk-...», «redacted-secret»,
// [REDACTED PRIVATE KEY] and [redacted: nesting limit]
var markerStarts = []string{"«redacted", "[redacted"}

// Words of an authorization scheme the redactor keeps in front of a token it masks, as in Bearer ***
var schemes = []string{"bearer", "basic", "token", "digest"}

// Characters filler around the word redacted is made of, as in ****redacted****
const fences = "*#=_-"

// Whether the value is a masked copy of a key rather than a key: the listing mask or a marker the redactor puts in place of a secret, and
// with shapes also the shapes a display shortens a key to, stars or a short head and tail around three dots. Spaces around it, quotes
// around it and an authorization scheme in front are no part of it, and a value that is one ${NAME} reference alone is never a mask. A
// value of several words is a mask when each word is one, as the redactor masks a header word by word: *** sk-pro...WXYZ. A word may keep
// the vendor prefix or the bot id the redactor leaves in front: sk-****WXYZ, xoxb-***, 123456789:***. Without shapes only the markers
// count, as a password a person chose may read Hello...2026 or ****
func Masked(value any, shapes bool) bool {
	text := candidate(value)
	if text == "" {
		return false
	}
	if marker(text) {
		return true
	}
	words := strings.FieldsFunc(text, space)
	return len(words) > 0 && !slices.ContainsFunc(words, func(word string) bool { return !maskedWord(word, shapes) })
}

// The masked copies of a kept key that a display or the redactor shows: ***, the listing mask, and the key cut to its first and last four
// characters or to its first six and last four. None for an empty value or for one ${NAME} reference alone, which is shown as it is. The
// marker that keeps nothing of a key is no entry, as every check refuses it as a marker first
func Masks(stored string) []string {
	if stored == "" || reference(strings.TrimFunc(stored, space)) {
		return nil
	}
	masks := []string{"***", Hidden}
	for _, mask := range []string{redact.Short(stored), redact.Ends(stored)} {
		if mask != "" {
			masks = append(masks, mask)
		}
	}
	return strs.Unique(masks)
}

// Whether a value written under the key may be a masked copy of a key, so the write is worth comparing with what is kept: a mask of any
// shape, or for a password any text holding three dots, as a password may hold spaces and so may its masks: my s...2026
func Suspect(key string, value any) bool {
	if Masked(value, true) {
		return true
	}
	text, ok := textOf(value)
	return ok && Password(key) && strings.Contains(text, "...")
}

// Whether writing the value under the key puts a masked copy of a key in place of the key. For any credential but a password every mask
// counts. A password counts a marker, or a masked copy of one of the stored values the write replaces, as the only mask of a password a
// person can have seen is that of the password kept; a stored value equal to the value is no write-back
func WriteBack(key string, value any, stored []any) bool {
	if !Password(key) {
		return Masked(value, true)
	}
	if Masked(value, false) {
		return true
	}
	text := candidate(value)
	if text == "" {
		return false
	}
	written, _ := textOf(value)
	return slices.ContainsFunc(stored, func(old any) bool {
		held, ok := textOf(old)
		return ok && held != written && slices.Contains(Masks(held), text)
	})
}

// Text of a value as a mask is looked for in it: without the spaces around it, then without the quotes around it, then without an
// authorization scheme and its spaces in front. Empty for a value that is no text and for one ${NAME} reference alone
func candidate(value any) string {
	text, ok := textOf(value)
	if !ok {
		return ""
	}
	text = unscheme(strings.Trim(strings.TrimFunc(text, space), `"'`))
	if reference(text) {
		return ""
	}
	return text
}

// The text a value holds, false for a value that is no text. A pointer is followed to what it points at
func textOf(value any) (string, bool) {
	if text, ok := value.(string); ok {
		return text, true
	}
	v := deref(reflect.ValueOf(value))
	if v.Kind() == reflect.String {
		return v.String(), true
	}
	return "", false
}

// The value a pointer or an interface holds, followed to the end, the invalid value for nil
func deref(v reflect.Value) reflect.Value {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

// Text with the authorization scheme in front and the spaces after it cut, as Bearer *** is ***; text with no scheme followed by a space
// stays as it is
func unscheme(text string) string {
	for _, scheme := range schemes {
		if rest, ok := cutFold(text, scheme); ok {
			if trimmed := strings.TrimLeftFunc(rest, space); len(trimmed) < len(rest) {
				return trimmed
			}
		}
	}
	return text
}

// Text after the word given at its start in any case, false when it does not start with the word
func cutFold(text, word string) (string, bool) {
	at := 0
	for _, w := range word {
		r, size := utf8.DecodeRuneInString(text[at:])
		if size == 0 || !strings.EqualFold(string(r), string(w)) {
			return text, false
		}
		at += size
	}
	return text[at:], true
}

// Whether the text is one ${NAME} reference alone, which stands for a value kept elsewhere and is never a mask
func reference(text string) bool {
	inner, ok := strings.CutPrefix(text, "${")
	if !ok {
		return false
	}
	inner, ok = strings.CutSuffix(inner, "}")
	return ok && inner != "" && !strings.Contains(inner, "}")
}

// Whether a word or a whole value is a marker put in place of a secret: the listing mask, a marker word, the start of a marker of the
// redactor, or the word redacted fenced by filler
func marker(text string) bool {
	if text == Hidden {
		return true
	}
	lower := strings.ToLower(text)
	started := slices.ContainsFunc(markerStarts, func(start string) bool { return strings.HasPrefix(lower, start) })
	return started || slices.Contains(markerWords, lower) || fenced(text)
}

// Whether the text is the word redacted fenced by filler, in any case: a run of two or more of one of the characters * # = _ -, spaces or
// none, the word, spaces or none, and a run of the same character to the end, such as ****redacted**** or == REDACTED ==. A password that
// only holds the word, such as MyRedactedPassword123!, is no mask
func fenced(text string) bool {
	if text == "" || !strings.ContainsRune(fences, rune(text[0])) {
		return false
	}
	fence := text[:1]
	run := len(text) - len(strings.TrimLeft(text, fence))
	if run < 2 {
		return false
	}
	rest, ok := cutFold(strings.TrimLeftFunc(text[run:], space), "redacted")
	if !ok {
		return false
	}
	rest = strings.TrimLeftFunc(rest, space)
	return rest != "" && strings.Trim(rest, fence) == ""
}

// Whether one word of a value is masked: a marker or, with shapes, a shape of a mask, alone or after the vendor prefix or bot id the
// redactor keeps
func maskedWord(word string, shapes bool) bool {
	if bare(word, shapes) {
		return true
	}
	at := prefixed.FindStringIndex(word)
	return at != nil && bare(word[at[1]:], shapes)
}

func bare(word string, shapes bool) bool {
	return marker(word) || shapes && (starred.MatchString(word) || shortened.MatchString(word))
}

// Whether the character is a space as words are split at: any Unicode space, and the separators of files, groups, records and units
func space(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}
