package tty

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// Title formats a window/tab title from mark and non-empty parts joined by " · ", stripping ANSI escapes and control runes.
func Title(mark string, parts ...string) string {
	var said []string
	for _, part := range parts {
		part = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
				return ' '
			}
			return r
		}, ansi.Strip(part))), " ")
		if part != "" {
			said = append(said, part)
		}
	}
	if len(said) == 0 {
		return mark
	}
	return strings.TrimSpace(mark + " " + strings.Join(said, " · "))
}

// pushTitle and popTitle manipulate the xterm window title stack.
const (
	pushTitle = "\x1b[22;0t"
	popTitle  = "\x1b[23;0t"
)

// titleDelta appends sequences to update the terminal title, pushing on initial set and popping on clear.
func titleDelta(b []byte, was, now string) []byte {
	switch {
	case was == now:
		return b
	case was == "":
		return append(append(b, pushTitle...), ansi.SetWindowTitle(now)...)
	case now == "":
		return append(append(b, ansi.SetWindowTitle("")...), popTitle...)
	}
	return append(b, ansi.SetWindowTitle(now)...)
}
