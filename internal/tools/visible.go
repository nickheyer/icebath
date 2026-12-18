package tools

import (
	"fmt"
	"strings"
	"sync"
	"unicode"

	"github.com/dlclark/regexp2/v2"
)

// Non-ASCII printable/control sequences that may contain hidden characters.
var unprintable = lazyRegexp("[^\x20-\x7e\t\n]+")

// Whitespace characters that can pad lines to push content off-screen.
const spaces = `[ \t\x{00a0}\x{1680}\x{2000}-\x{200a}\x{202f}\x{205f}\x{3000}]`

// Trailing or leading padding runs of excessive whitespace.
var padding = sync.OnceValue(func() *regexp2.Regexp {
	return regexp2.MustCompile(`(?<=\S)` + spaces + `{21,}|(?m:^)` + spaces + `{65,}`)
})

// Runs of three or more consecutive blank lines.
var blanks = lazyRegexp(`\n(?:` + spaces + `*\n){3,}`)

// blankGlyph reports whether r is a format or invisible rune that renders with zero width despite not being category C: a listed
// filler, a variation selector or a supplementary variation selector.
func blankGlyph(r rune) bool {
	return strings.ContainsRune("͏ᅟᅠ឴឵᠋᠌᠍᠏⠀ㅤﾠ", r) || r >= 0xfe00 && r < 0xfe10 || r >= 0xe0100 && r < 0xe01f0
}

// Visible renders text safely for user prompts by escaping hidden/control characters and collapsing excessive blank lines and whitespace padding.
func Visible(text string) string {
	if text == "" {
		return ""
	}
	out := unprintable().ReplaceAllStringFunc(text, escapeHidden)
	out = blanks().ReplaceAllStringFunc(out, func(run string) string {
		return fmt.Sprintf("\n⟨+%d blank lines⟩\n", strings.Count(run, "\n")-1)
	})
	padded, err := padding().ReplaceFunc(out, func(m regexp2.Match) string {
		return fmt.Sprintf(" ⟨+%d whitespace chars⟩ ", len([]rune(m.String())))
	}, -1, -1)
	if err != nil {
		return out
	}
	return padded
}

func hidden(r rune) bool {
	assigned := unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z, unicode.C)
	return blankGlyph(r) || unicode.Is(unicode.C, r) || !assigned || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r)
}

// escapeHidden escapes invisible runes in run, collapsing 4+ identical consecutive runes into a count marker.
func escapeHidden(run string) string {
	var b strings.Builder
	runes := []rune(run)
	for i := 0; i < len(runes); {
		r, n := runes[i], 1
		for i+n < len(runes) && runes[i+n] == r {
			n++
		}
		switch {
		case !hidden(r):
			b.WriteString(strings.Repeat(string(r), n))
		case n >= 4:
			fmt.Fprintf(&b, "⟨%s ×%d⟩", escape(r), n)
		default:
			b.WriteString(strings.Repeat(escape(r), n))
		}
		i += n
	}
	return b.String()
}

func escape(r rune) string {
	switch {
	case r < 0x100:
		return fmt.Sprintf(`\x%02x`, r)
	case r < 0x10000:
		return fmt.Sprintf(`\u%04x`, r)
	}
	return fmt.Sprintf(`\U%08x`, r)
}
