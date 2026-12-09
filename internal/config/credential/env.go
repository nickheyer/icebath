package credential

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Characters no value of the .env keeps beside the controls below a space: DEL, which a Windows prompt types for Escape, and the Unicode
// line breaks NEL, LINE SEPARATOR and PARAGRAPH SEPARATOR, at which a reader of the file ends a line
var unwritable = []rune{0x7f, 0x85, 0x2028, 0x2029}

// How many characters taken out of a credential its warning names before it counts the rest
const namedChars = 5

// The value of a variable as the .env keeps it, and a warning when characters a key can't have were taken out of a credential, empty when
// none was. Every value loses the controls below a space, DEL and the Unicode line breaks, which would end its line of the file early or
// which the environment of a process can't hold; a value that is no credential keeps its TABs and every character beyond ASCII, as a path
// or a name may hold them. A credential, a variable a setting declares secret or one whose name says it goes into a header of a request,
// also loses its TABs and its characters beyond ASCII, which a request can't carry: a key copied from a PDF or a web page holds letters
// that only look like the right ones. A credential that is a masked copy of a key keeps them, so EnvRefusal refuses the mask as it was
// shown and never a stripped copy that no longer reads as one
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
			taken = append(taken, fmt.Sprintf("character %d: %s, a byte that is no character", nth, strconv.Quote(value[at:at+size])))
		case r > unicode.MaxASCII:
			taken = append(taken, fmt.Sprintf("character %d: %s, U+%04X", nth, strconv.Quote(string(r)), r))
		default:
			cleaned.WriteString(value[at : at+size])
		}
		at += size
	}
	var b strings.Builder
	fmt.Fprintf(&b, "⚠ %s held characters that an API key can't have, and they were taken out. That happens when a key is copied from a PDF or a\n"+
		"  web page that swaps letters for ones that look the same.\n", name)
	for i, line := range taken[:min(len(taken), namedChars)] {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString("  " + line)
	}
	if more := len(taken) - namedChars; more > 0 {
		b.WriteString("\n  and " + strs.Number(float64(more)) + " more")
	}
	b.WriteString("\n  If the key is refused, copy it again from the provider's website.")
	return cleaned.String(), b.String()
}

// Refusal of a write of a credential to the .env when the value is a masked copy of a key, nil for any other write. A credential is a
// variable whose name says so by Secret or that a setting declares secret. The stored values are those the variable holds now, in the
// .env and in the environment of the profile: a password is refused a marker or a masked copy of one of them, any other credential every
// mask. The value is judged as the .env would keep it, so a control left after a mask hides nothing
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
	return fmt.Errorf("icebath did not save %s, because the value is a masked copy of a key, not the key itself. Enter the real key, or "+
		"leave %s as it is.", name, name)
}

// The value without the characters no line of the .env keeps: every control below a space but the TAB of a value that is no credential,
// DEL and the Unicode line breaks. Bytes that are no character stay as they are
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

// Whether every byte of the text is ASCII
func ascii(text string) bool {
	for i := range len(text) {
		if text[i] > unicode.MaxASCII {
			return false
		}
	}
	return true
}
