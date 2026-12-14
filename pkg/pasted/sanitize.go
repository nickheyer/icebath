package pasted

import (
	"regexp"
	"strings"
)

// wrappers are the bracketed paste markers a terminal sends around a paste, raw and in the caret form some terminals echo, in the
// order they are removed.
var wrappers = [...]string{"\x1b[200~", "\x1b[201~", "^[[200~", "^[[201~"}

// Degraded visible forms of the paste markers, left behind when the escape byte or the bracket was eaten. They are removed only at a
// word boundary so a literal such as "tag[200~x" in ordinary text stays intact. A boundary is white space as Unicode defines it or
// one of the punctuation marks listed.
var (
	leakedOpen      = regexp.MustCompile(`(^|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}>:\])])\[200~`)
	leakedClose     = regexp.MustCompile(`\[201~($|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}<\[():;.,!?])`)
	leakedOpenTail  = regexp.MustCompile(`(^|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}>:\])])00~`)
	leakedCloseTail = regexp.MustCompile(`01~($|[\t-\r\x{1c}-\x{1f}\x{85}\p{Z}<\[():;.,!?])`)
)

// artifact is the corruption signature some desktop terminals repeat at the end of a paste whose wrappers leaked.
const artifact = "~[[e"

// artifactRepeats is the fewest trailing repeats of artifact that count as corruption rather than text.
const artifactRepeats = 4

// StripWrappers removes leaked bracketed paste markers from text: the raw and caret forms everywhere, and the degraded visible
// forms "[200~", "[201~", "00~" and "01~" only where they start or end a word.
func StripWrappers(text string) string {
	if text == "" {
		return text
	}
	for _, wrapper := range wrappers {
		text = strings.ReplaceAll(text, wrapper, "")
	}
	text = leakedOpen.ReplaceAllString(text, "$1")
	text = closing(leakedClose, text)
	text = leakedOpenTail.ReplaceAllString(text, "$1")
	return closing(leakedCloseTail, text)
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

// CollapseArtifacts drops a trailing run of at least four repeats of the desktop paste corruption signature "~[[e", along with the
// partial signature in front of the run.
func CollapseArtifacts(text string) string {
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

// Sanitize normalizes invalid UTF-8 and removes terminal paste debris from text a person typed or pasted.
func Sanitize(text string) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	return CollapseArtifacts(StripWrappers(text))
}
