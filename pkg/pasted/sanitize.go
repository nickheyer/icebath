package pasted

import (
	"regexp"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/safetext"
)

// wrappers are the bracketed paste markers a terminal sends around a paste, raw and in the caret form some terminals echo, in the
// order they are removed.
var wrappers = [...]string{"\x1b[200~", "\x1b[201~", "^[[200~", "^[[201~"}

// Degraded visible forms of the paste markers, left behind when the escape byte or the bracket was eaten. They are removed only at a
// word boundary so a literal such as "tag[200~x" in ordinary text stays intact. A boundary is white space as Unicode defines it or
// one of the punctuation marks listed. The patterns are compiled on first use.
var (
	leakedOpen      = lazyRegexp(`(^|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}>:\])])\[200~`)
	leakedClose     = lazyRegexp(`\[201~($|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}<\[():;.,!?])`)
	leakedOpenTail  = lazyRegexp(`(^|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}>:\])])00~`)
	leakedCloseTail = lazyRegexp(`01~($|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}<\[():;.,!?])`)
)

// artifact is the corruption signature some desktop terminals repeat at the end of a paste whose wrappers leaked.
const artifact = "~[[e"

// artifactRepeats is the fewest trailing repeats of artifact that count as corruption rather than text.
const artifactRepeats = 4

// stripWrappers removes leaked bracketed paste markers from text: the raw and caret forms everywhere, and the degraded visible
// forms "[200~", "[201~", "00~" and "01~" only where they start or end a word.
func stripWrappers(text string) string {
	if text == "" {
		return text
	}
	for _, wrapper := range wrappers {
		text = strings.ReplaceAll(text, wrapper, "")
	}
	text = leakedOpen().ReplaceAllString(text, "$1")
	text = closing(leakedClose(), text)
	text = leakedOpenTail().ReplaceAllString(text, "$1")
	return closing(leakedCloseTail(), text)
}

// closing removes each match of a closing-marker pattern while keeping the boundary character the pattern also matched. The kept
// character can begin the next marker, so it repeats until nothing changes, which removes back-to-back markers as a lookahead would.
func closing(pattern *regexp.Regexp, text string) string {
	for {
		next := pattern.ReplaceAllString(text, "$1")
		if next == text {
			return text
		}
		text = next
	}
}

// collapseArtifacts drops a trailing run of at least four repeats of the desktop paste corruption signature "~[[e", along with the
// partial signature in front of the run.
func collapseArtifacts(text string) string {
	end, repeats := len(text), 0
	for end >= len(artifact) && text[end-len(artifact):end] == artifact {
		repeats++
		end -= len(artifact)
	}
	if repeats < artifactRepeats {
		return text
	}
	switch {
	case strings.HasSuffix(text[:end], "[e"):
		end -= 2
	case strings.HasSuffix(text[:end], "["):
		end--
	}
	return text[:end]
}

// invisible reports whether r is a zero-width space, word joiner, invisible math operator, or byte order mark.
// ZWJ (U+200D) and ZWNJ (U+200C) are preserved for emoji and script shaping.
func invisible(r rune) bool {
	return r == '\u200b' || r >= '\u2060' && r <= '\u2064' || r == '\ufeff'
}

// stripInvisible drops zero-width formatting characters matched by invisible while leaving clean strings unchanged.
func stripInvisible(text string) string {
	if !strings.ContainsFunc(text, invisible) {
		return text
	}
	return strings.Map(func(r rune) rune {
		if invisible(r) {
			return -1
		}
		return r
	}, text)
}

// Sanitize normalizes invalid UTF-8 and removes terminal paste debris, escape sequences, control characters, and hidden
// Unicode formatting controls.
func Sanitize(text string) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	for {
		next := stripWrappers(text)
		next = safetext.SanitizeDisplay(next)
		next = safetext.StripToolMetadata(next)
		next = stripInvisible(next)
		next = collapseArtifacts(next)
		if next == text {
			return text
		}
		text = next
	}
}
