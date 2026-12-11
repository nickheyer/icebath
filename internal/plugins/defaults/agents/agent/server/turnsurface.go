package server

import (
	"cmp"
	"strings"
)

// bargedIn returns q with the barge-in note before the model's text when the user cut off the previous spoken reply before sending
// it. The display keeps the words the user said, so the stored message stays theirs. A text that already opens with the note keeps
// one copy.
func (q queued) bargedIn() queued {
	if !q.cut || strings.HasPrefix(q.text, speechInterrupted+"\n\n") {
		return q
	}
	q.display = cmp.Or(q.display, q.text)
	q.text = speechInterrupted + "\n\n" + q.text
	return q
}

// takeCut moves the session's barge-in mark onto message, so the note rides the message the user sent next and is committed with
// its admission. Requires r.mu.
func (r *run) takeCut(message *writing) {
	message.cut, r.cut = r.cut, false
	message.voiced = message.voice
}

// giveCut puts a barge-in mark back on the session when the message that took it was refused, so the next message carries it.
// Requires r.mu.
func (r *run) giveCut(message writing) {
	r.cut = r.cut || message.cut
}
