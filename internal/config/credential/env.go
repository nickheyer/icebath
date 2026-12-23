package credential

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// unwritable lists control characters stripped from all .env values: DEL (0x7F) and Unicode line breaks (NEL, LS, PS).
var unwritable = []rune{0x7f, 0x85, 0x2028, 0x2029}

// namedChars is the maximum number of stripped characters listed individually in a warning.
const namedChars = 5

// EnvValue sanitizes a variable value for .env storage and returns a warning if non-ASCII bytes or invalid UTF-8 were removed from a credential.
// Non-credentials retain tabs and non-ASCII characters. Masked credential copies remain intact so EnvRefusal can reject them.
func EnvValue(name, value string, secret bool) (string, string) {
	credential := secret || HeaderEnv(name)
	value = writable(value, credential)
	if !credential || ascii(value) || Masked(value, !Password(name)) {
		return value, ""
	}
	var cleaned strings.Builder
	var taken []string
	for at, nth := 0, 1; at < len(value); nth++ {
		r, size := utf8.DecodeRuneInString(value[at:])
		switch {
		case r == utf8.RuneError && size == 1:
			taken = append(taken, fmt.Sprintf("character %d: %s, invalid UTF-8 byte", nth, strconv.Quote(value[at:at+size])))
		case r > unicode.MaxASCII:
			taken = append(taken, fmt.Sprintf("character %d: %s, U+%04X", nth, strconv.Quote(string(r)), r))
		default:
			cleaned.WriteString(value[at : at+size])
		}
		at += size
	}
	var b strings.Builder
	fmt.Fprintf(&b, "⚠ %s contained characters that an API key cannot use, so they were removed. This happens when a key is copied from a PDF or\n"+
		"  web page that substitutes lookalike characters.\n", name)
	for i, line := range taken[:min(len(taken), namedChars)] {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("  " + line)
	}
	if more := len(taken) - namedChars; more > 0 {
		b.WriteString("\n  and " + strs.Number(float64(more)) + " more")
	}
	b.WriteString("\n  If the key is rejected, copy it again from the provider's website.")
	return cleaned.String(), b.String()
}

// EnvRefusal rejects writing a masked credential copy to .env, returning *MaskError for the variable or nil if allowed.
// Password variables only reject markers or masked copies of their currently stored values, and all other credentials reject any mask
// shape.
func EnvRefusal(name, value string, secret bool, stored ...string) error {
	value = writable(value, secret || HeaderEnv(name))
	if !(Secret(name) || secret) || !Suspect(name, value) {
		return nil
	}
	var held []any
	if Password(name) {
		for _, old := range stored {
			held = append(held, old)
		}
	}
	if !WriteBack(name, value, held) {
		return nil
	}
	return &MaskError{Variable: name}
}

// writable strips control characters below space (keeping tabs for non-credentials), DEL, and Unicode line breaks. Invalid UTF-8 bytes remain unchanged.
func writable(value string, credential bool) string {
	var b strings.Builder
	for at := 0; at < len(value); {
		r, size := utf8.DecodeRuneInString(value[at:])
		if !(r < ' ' && (r != '\t' || credential) || slices.Contains(unwritable, r)) {
			b.WriteString(value[at : at+size])
		}
		at += size
	}
	return b.String()
}

// ascii reports whether text contains only ASCII bytes.
func ascii(text string) bool {
	for i := range len(text) {
		if text[i] > unicode.MaxASCII {
			return false
		}
	}
	return true
}
