package tty

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/x/ansi"
)

// Title returns the window and tab title built from a mark and parts: the mark, then every part that has text, in full, joined by a
// middle dot. The terminal cuts the title to fit the tab. Title strips every escape sequence and control character, so no part, for
// example a title that a model wrote, can end the title sequence and start other sequences.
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

// pushTitle and popTitle push and pop the window and tab title on the title stack that xterm and compatible terminals keep. The terminal
// title goes on the stack when the program first sets a title, and comes back when the program clears its title or exits.
const (
	pushTitle = "\x1b[22;0t"
	popTitle  = "\x1b[23;0t"
)

// titleDelta appends the sequences that change the window and tab title from the previous title (was) to the new title (now). When the
// program sets its first title, titleDelta pushes the terminal title onto the stack before it sets the new title. When the program clears
// its title, titleDelta clears the title first for a terminal without a title stack and then pops the terminal title back. It appends
// nothing when the title is unchanged.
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
