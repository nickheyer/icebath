package safetext

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Reveal escapes invisible, control, or deceptive characters in text without removing anything.
// Intended for user-reviewed text such as approval commands where every executed byte must be visible.
//
// Printable characters, TAB, LF, emoji flag tag sequences, in-context joiners, and variation
// selectors are preserved. Everything else is escaped one rune or byte at a time so escape
// sequence payloads remain readable after their introducer:
//
//   - CR as \r, other C0 controls, ESC, and DEL as \xNN
//   - C1 controls (U+0080 to U+009F) as \u00NN
//   - invalid UTF-8 bytes as \xNN
//   - bidi controls, zero-width/format characters, TAG characters, non-ASCII spaces, line and
//     paragraph separators, blank look-alikes, private-use, and unassigned code points as \uNNNN
//     (or \UNNNNNNNN above U+FFFF)
//
// Unchanged input is returned verbatim, so Reveal(text) != text indicates hidden characters were present. Revealing revealed text
// returns it unchanged, so a server and its client may both reveal the same text.
func Reveal(text string) string {
	if !strings.ContainsFunc(text, hidden) {
		return text
	}
	var out strings.Builder
	out.Grow(len(text) + 16)
	// prev is the last unescaped rune written (0 at start or after an escape), used to validate joiners and selectors.
	var prev rune
	for i := 0; i < len(text); {
		r, size := utf8.DecodeRuneInString(text[i:])
		switch {
		case r == utf8.RuneError && size <= 1:
			fmt.Fprintf(&out, `\x%02x`, text[i])
			prev = 0
		case r == utf8.RuneError:
			// Preserve literal U+FFFD replacement characters.
			out.WriteRune(r)
			prev = r
		case r == 0x1F3F4:
			// Preserve subdivision flag tag sequences through the cancel tag.
			out.WriteRune(r)
			prev = r
			if n := flagTags(text[i+size:]); n > 0 {
				out.WriteString(text[i+size : i+size+n])
				size += n
			}
		case joiner(r) && joins(prev) && joins(next(text[i+size:])):
			out.WriteRune(r)
		case selector(r) && varies(prev, r, next(text[i+size:])):
			out.WriteRune(r)
		case hidden(r):
			out.WriteString(escaped(r))
			prev = 0
		default:
			out.WriteRune(r)
			prev = r
		}
		i += size
	}
	return out.String()
}

// hidden reports whether r is not shown as itself by Reveal, unless its place makes it part of what is drawn.
func hidden(r rune) bool {
	switch {
	case r == '\t' || r == '\n' || r == ' ':
		return false
	case r == utf8.RuneError:
		// Matches both invalid UTF-8 bytes and literal U+FFFD, which Reveal distinguishes by decoded byte length.
		return true
	case r < 0x20 || r >= 0x7f && r <= 0x9f:
		return true
	case joiner(r) || selector(r) || tag(r):
		return true
	case unicode.In(r, unicode.Zs, unicode.Zl, unicode.Zp, unicode.Cf, unicode.Co, unicode.Cs):
		return true
	case blank(r):
		return true
	}
	return !unicode.IsGraphic(r)
}

// blank reports whether r is drawn as nothing or as empty space although Unicode classes it as a letter, mark or symbol.
func blank(r rune) bool {
	switch r {
	case 0x034F, 0x115F, 0x1160, 0x17B4, 0x17B5, 0x2800, 0x3164, 0xFFA0:
		return true
	}
	return false
}

// joiner reports whether r is the zero-width joiner or non-joiner, which shape the characters around them in emoji and in several
// scripts and are invisible anywhere else.
func joiner(r rune) bool { return r == 0x200C || r == 0x200D }

// joins reports whether r is a character a joiner can attach to: a visible one outside ASCII. Between ASCII characters, at the edge
// of a word and next to another hidden character a joiner shapes nothing and only hides.
func joins(r rune) bool {
	return r > 0x7f && !hidden(r) && !unicode.IsSpace(r) || selector(r)
}

// selector reports whether r is a variation selector, which picks a form of the character before it and is invisible itself.
func selector(r rune) bool {
	return r >= 0xFE00 && r <= 0xFE0F || r >= 0xE0100 && r <= 0xE01EF || r >= 0x180B && r <= 0x180D || r == 0x180F
}

// varies reports whether the selector r after prev varies a character: a visible one outside ASCII, or a digit, # or * that the
// enclosing keycap after the selector turns into a keycap emoji.
func varies(prev, r, following rune) bool {
	if prev > 0x7f && !hidden(prev) && !unicode.IsSpace(prev) {
		return true
	}
	return r == 0xFE0F && following == 0x20E3 && (prev >= '0' && prev <= '9' || prev == '#' || prev == '*')
}

// next returns the first valid rune in text, or 0 if text is empty or starts with invalid UTF-8.
func next(text string) rune {
	r, size := utf8.DecodeRuneInString(text)
	if r == utf8.RuneError && size <= 1 {
		return 0
	}
	return r
}

// flagTags returns the byte length of a leading emoji subdivision flag tag sequence (2 to 6
// alphanumeric tags terminated by the cancel tag U+E007F), or 0 if none is present.
func flagTags(text string) int {
	count, at := 0, 0
	for at < len(text) {
		r, size := utf8.DecodeRuneInString(text[at:])
		switch {
		case r == 0xE007F:
			if count >= 2 {
				return at + size
			}
			return 0
		case r >= 0xE0020 && r <= 0xE007E && count < 6:
			count++
			at += size
		default:
			return 0
		}
	}
	return 0
}

// escaped returns the visible escape Reveal writes for r.
func escaped(r rune) string {
	switch {
	case r == '\r':
		return `\r`
	case r < 0x20 || r == 0x7f:
		return fmt.Sprintf(`\x%02x`, r)
	case r <= 0xFFFF:
		return fmt.Sprintf(`\u%04x`, r)
	}
	return fmt.Sprintf(`\U%08x`, r)
}
