package gateway

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// The word the agent answers with alone to leave a message without a reply, as the agent is told it
const silenceWord = "[SILENT]"

// Every way of writing that word that is read as it, in capitals
var silenceWords = []string{silenceWord, "SILENT", "NO_REPLY", "NO REPLY", "[静默]", "静默", "[沉默]", "沉默"}

// Longest text read as the word for staying silent
const silenceLimit = 64

// What the chat is sent in place of a reply left out where one was waited for
const unexpectedSilence = "The agent chose to say nothing, though this message was written to it. Send it again, or word it another way."

// What the agent is told of staying silent in a chat where it may leave any message alone, and in a chat of several people
const (
	silenceAny  = "You may leave a message in this chat unanswered: reply with only " + silenceWord + ", and nothing is posted."
	silenceSome = "Not every message in this chat is meant for you. When a message that does not mention you does not need an answer, reply with " +
		"only " + silenceWord + ", and nothing is posted."
)

// The text as the words for staying silent are compared: in capitals, a run of blank space as one space, and both without the marks of
// punctuation around it, brackets aside, so a word a model wrote in bold or closed with a full stop is still read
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

// Whether the text is the word for staying silent and nothing else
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

// Whether the text may yet grow into the word for staying silent, being the start of one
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

// The text before its last line, and that line, blank space after the text aside. No text before for a single line
func lastLine(text string) (before, line string) {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	at := strings.LastIndex(text, "\n")
	if at < 0 {
		return "", text
	}
	return strings.TrimRightFunc(text[:at], unicode.IsSpace), text[at+1:]
}

// A reply without the word for staying silent that closes it on a line of its own, which a model adds to a reply it did write. The word
// alone is left as it is
func unmarked(text string) string {
	if before, line := lastLine(text); strings.TrimSpace(before) != "" && silent(line) {
		return before
	}
	return text
}

// What of a reply being written the chat may be shown: nothing while it may yet be the word for staying silent alone, and none of a last
// line that may yet become that word
func unsaid(text string) string {
	if silentSoFar(text) {
		return ""
	}
	if before, line := lastLine(text); strings.TrimSpace(before) != "" && silentSoFar(line) {
		return before
	}
	return text
}

// What the chat is sent for a message the agent wrote: nothing for the word for staying silent, unless it ends a reply the chat waited
// for, which is said in its place. Any other text without that word closing it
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
