package credential

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Hidden is the placeholder shown in settings lists for a secret value, and a write that is sent it back keeps the stored secret.
const Hidden = "••••••••"

var (
	// shortened matches truncated key masks like sk-p...7890, sk-pro...WXYZ, or sk-....
	shortened = lazyRegexp(`^\S{0,8}(?:\.\.\.|\x{2026})(?:\S{4})?$`)
	// starred matches star-masked values with at most four trailing characters (e.g. *** or ****WXYZ).
	starred = lazyRegexp(`^\*{3,}\S{0,4}$`)
	// prefixed matches a Telegram bot ID or vendor prefix (e.g. sk- or xoxb-) retained before a masked body.
	prefixed = lazyRegexp(`^(?:\p{Nd}+:|[A-Za-z][A-Za-z0-9]{0,7}[-_])`)
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// markerWords lists case-insensitive full-value redaction markers.
var markerWords = []string{"[redacted]", "<redacted>", "(redacted)", "redacted", "[redaction-unverified]"}

// markerStarts lists case-insensitive prefixes of redaction markers such as [REDACTED PRIVATE KEY] and «redacted-secret».
var markerStarts = []string{"«redacted", "[redacted"}

// schemes lists authorization scheme prefixes stripped before checking for a masked token.
var schemes = []string{"bearer", "basic", "token", "digest"}

// fences lists delimiter characters used around the word "redacted" (e.g. ****redacted****).
const fences = "*#=_-"

// Masked reports whether value is a masked placeholder or redaction marker rather than a real key.
// When shapes is true, display-shortened and star-masked shapes also match. A standalone ${NAME} reference never matches.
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

// Masks returns the masked representations of stored shown by displays and the redactor, or nil for empty strings and ${NAME} references.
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

// Suspect reports whether value looks like a mask or, for password keys, contains "...".
func Suspect(key string, value any) bool {
	if Masked(value, true) {
		return true
	}
	text, ok := textOf(value)
	return ok && Password(key) && strings.Contains(text, "...")
}

// WriteBack reports whether writing value under key would overwrite a secret with a masked copy.
// Non-password keys reject any mask shape, and passwords reject markers or masks of their stored values.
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

// candidate normalizes value by stripping surrounding whitespace, quotes, and authorization schemes, and returns "" for non-strings or
// ${NAME} references.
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

// textOf extracts the underlying string from value, following pointers and interfaces.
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

// deref unwraps pointers and interfaces to the underlying reflect.Value, returning a zero value for nil.
func deref(v reflect.Value) reflect.Value {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return reflect.Value{}
		}
		v = v.Elem()
	}
	return v
}

// unscheme strips a leading authorization scheme followed by whitespace, leaving other text unchanged.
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

// cutFold trims a case-insensitive word prefix from text.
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

// reference reports whether text is a single ${NAME} variable reference.
func reference(text string) bool {
	inner, ok := strings.CutPrefix(text, "${")
	if !ok {
		return false
	}
	inner, ok = strings.CutSuffix(inner, "}")
	return ok && inner != "" && !strings.Contains(inner, "}")
}

// marker reports whether text is Hidden, a redaction marker word/prefix, or fenced "redacted".
func marker(text string) bool {
	if text == Hidden {
		return true
	}
	lower := strings.ToLower(text)
	started := slices.ContainsFunc(markerStarts, func(start string) bool { return strings.HasPrefix(lower, start) })
	return started || slices.Contains(markerWords, lower) || fenced(text)
}

// fenced reports whether text is "redacted" (case-insensitive) enclosed by runs of two or more identical fence characters.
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

// maskedWord reports whether word is a mask, optionally after a vendor prefix or bot ID.
func maskedWord(word string, shapes bool) bool {
	if bare(word, shapes) {
		return true
	}
	at := prefixed().FindStringIndex(word)
	return at != nil && bare(word[at[1]:], shapes)
}

func bare(word string, shapes bool) bool {
	return marker(word) || shapes && (starred().MatchString(word) || shortened().MatchString(word))
}

// space reports whether r is Unicode whitespace or an ASCII separator (0x1C-0x1F).
func space(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}
