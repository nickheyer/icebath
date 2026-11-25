package tty

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// Title of the terminal's window and tab made of a mark and parts, as alpha composes it: the mark, then the parts that say something, the
// first cut to the columns given with an ellipsis, joined by a middle dot. Every escape sequence and control character is left out, so no
// part, such as a title a model wrote, can end the title's sequence and write one of its own
func Title(mark string, columns int, parts ...string) string {
	var said []string
	for i, part := range parts {
		part = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
				return ' '
			}
			return r
		}, ansi.Strip(part))), " ")
		if i == 0 && columns > 0 && ansi.StringWidth(part) > columns {
			part = ansi.Truncate(part, columns-1, "") + "…"
		}
		if part != "" {
			said = append(said, part)
		}
	}
	if len(said) == 0 {
		return mark
	}
	return strings.TrimSpace(mark + " " + strings.Join(said, " · "))
}

// Sequences xterm and the terminals that follow it keep the title of the window and tab on a stack with: the title of the terminal is put
// aside as the program first names it, and taken back as the program stops naming it or ends
const (
	pushTitle = "\x1b[22;0t"
	popTitle  = "\x1b[23;0t"
)

// Sequences that take the title of the terminal's window and tab from what the program asked before to what it asks now: the terminal's own
// title put aside as the program first names it, the new title after, and the terminal's own taken back once the program names it no more,
// its title cleared first for a terminal that keeps no stack. Nothing when the title stays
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
