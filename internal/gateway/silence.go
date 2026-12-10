package gateway

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// silenceWord is the sentinel token the agent outputs alone to suppress a reply.
const silenceWord = "[SILENT]"

// silenceWords lists accepted uppercase variants of silenceWord.
var silenceWords = []string{silenceWord, "SILENT", "NO_REPLY", "NO REPLY", "[静默]", "静默", "[沉默]", "沉默"}

// silenceLimit is the maximum rune count considered for a silence token.
const silenceLimit = 64

// unexpectedSilence is posted when the agent outputs a silence token for a message requiring a reply.
const unexpectedSilence = "The agent returned no reply for this message. Send it again or rephrase it."

// Instructions appended to system prompts when silent replies are permitted.
const (
	silenceAny  = "You may skip replying in this chat by responding with only " + silenceWord + "."
	silenceSome = "Not every message in this chat is addressed to you. When an unmentioned message needs no reply, respond with only " +
		silenceWord + "."
)

// bare returns normalized uppercase candidates for text with outer punctuation stripped (keeping brackets),
// or nil if text is empty or exceeds silenceLimit.
func bare(text string) []string {
	text = strings.TrimSpace(text)
	if count := utf8.RuneCountInString(text); count == 0 || count > silenceLimit {
		return nil
	}
	plain := func(text string) string { return strings.Join(strings.Fields(strings.ToUpper(text)), " ") }
	stripped := strings.TrimSpace(strings.TrimFunc(text, func(r rune) bool {
		return r != '[' && r != ']' && (unicode.IsPunct(r) || unicode.IsSymbol(r))
	}))
	if stripped == text {
		return []string{plain(text)}
	}
	return []string{plain(text), plain(stripped)}
}

// silent reports whether text consists solely of a recognized silence token.
func silent(text string) bool {
	for _, form := range bare(text) {
		for _, word := range silenceWords {
			if form == word {
				return true
			}
		}
	}
	return false
}

// silentSoFar reports whether text is a non-empty prefix of any recognized silence token.
func silentSoFar(text string) bool {
	for _, form := range bare(text) {
		for _, word := range silenceWords {
			if form != "" && strings.HasPrefix(word, form) {
				return true
			}
		}
	}
	return false
}

// lastLine splits text (ignoring trailing whitespace) into the prefix before the final newline and the final line.
func lastLine(text string) (before, line string) {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	at := strings.LastIndex(text, "\n")
	if at < 0 {
		return "", text
	}
	return strings.TrimRightFunc(text[:at], unicode.IsSpace), text[at+1:]
}

// unmarked strips a trailing silence-token line from a multi-line reply while leaving standalone tokens intact.
func unmarked(text string) string {
	if before, line := lastLine(text); strings.TrimSpace(before) != "" && silent(line) {
		return before
	}
	return text
}

// unsaid returns the streamable prefix of text, withholding potential silence tokens until disambiguated.
func unsaid(text string) string {
	if silentSoFar(text) {
		return ""
	}
	if before, line := lastLine(text); strings.TrimSpace(before) != "" && silentSoFar(line) {
		return before
	}
	return text
}

// voiced normalizes a completed agent reply for delivery, suppressing silent replies when permitted
// or substituting unexpectedSilence when a reply was required.
func (r *route) voiced(text string, interim bool) string {
	if !silent(text) {
		return unmarked(text)
	}
	r.mu.Lock()
	quiet := r.Quiet
	r.mu.Unlock()
	if interim || quiet {
		return ""
	}
	return unexpectedSilence
}
