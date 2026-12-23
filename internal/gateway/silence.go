package gateway

import (
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/gateway/silence"
)

// endToken is the end-of-sequence control token some providers leak, as written, at the end of a finished reply. It is transport
// metadata and nothing the model said, so a chat is never shown it.
const endToken = "<|eos|>"

// unended returns text without the run of end tokens that closes it, with the space around the run. A token anywhere else, such as
// in an example the reply gives, stays as it is.
func unended(text string) string {
	trimmed := strings.TrimRightFunc(text, unicode.IsSpace)
	cut := trimmed
	for strings.HasSuffix(cut, endToken) {
		cut = strings.TrimSuffix(cut, endToken)
	}
	if len(cut) == len(trimmed) {
		return text
	}
	return strings.TrimRightFunc(cut, unicode.IsSpace)
}

// unendedSoFar returns the part of a growing reply that can be shown: without a closing run of end tokens, and without a tail that
// may still grow into one.
func unendedSoFar(text string) string {
	text = unended(text)
	for n := len(endToken) - 1; n > 0; n-- {
		if strings.HasSuffix(text, endToken[:n]) {
			return text[:len(text)-n]
		}
	}
	return text
}

// unexpectedSilence is posted when the agent outputs a silence token for a message requiring a reply.
const unexpectedSilence = "The agent returned no reply for this message. Send it again or rephrase it."

// Instructions appended to system prompts when silent replies are permitted.
const (
	silenceAny  = "You may skip replying in this chat by responding with only " + silence.Marker + "."
	silenceSome = "Not every message in this chat is addressed to you. When an unmentioned message needs no reply, respond with only " +
		silence.Marker + "."
)

// silent reports whether text consists solely of a recognized silence token.
func silent(text string) bool {
	return silence.Is(text)
}

// unmarked strips a trailing silence-token line from a multi-line reply while leaving standalone tokens intact.
func unmarked(text string) string {
	return silence.Unmarked(text)
}

// unsaid returns the streamable prefix of text, withholding potential silence tokens until disambiguated.
func unsaid(text string) string {
	return unendedSoFar(silence.Speakable(text))
}

// voiced normalizes a completed agent reply for delivery, suppressing silent replies when permitted
// or substituting unexpectedSilence when a reply was required.
func (r *route) voiced(text string, interim bool) string {
	text = unended(text)
	if !silent(text) {
		return unmarked(text)
	}
	r.mu.Lock()
	// A bot's message may end the exchange in silence even when it addressed the chat: the notice would be one more message for it
	// to answer (replyrule.go).
	quiet := r.Quiet || r.starter.Bot
	r.mu.Unlock()
	if interim || quiet {
		return ""
	}
	return unexpectedSilence
}
