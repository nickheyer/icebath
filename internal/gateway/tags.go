package gateway

import (
	"strings"
	"unicode"
)

// tagSafe returns a sender display name made safe to sit inside a "[name]" tag the gateway builds for the agent. Display names are
// chosen by the sender: line breaks, control and format characters become spaces, and the tag's own delimiters ("[", "]" and the "|"
// that would precede an ID) are dropped, so a name can neither end the tag early nor forge a second tag, ID or line inside it.
func tagSafe(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case r == '[' || r == ']' || r == '|':
			return -1
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.IsSpace(r):
			return ' '
		}
		return r
	}, name)
	return strings.Join(strings.Fields(name), " ")
}
