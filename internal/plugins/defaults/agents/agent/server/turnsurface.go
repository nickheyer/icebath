package server

import (
	"cmp"
)

// bargedIn returns q with the barge-in note before the model's text when the user cut off the previous spoken reply before sending
// it, naming the words of that reply they had heard. The display keeps the words the user said, so the stored message stays theirs. A
// text that already opens with the note keeps one copy.
func (q queued) bargedIn() queued {
	if _, noted := cutBarge(q.text); !q.cut || noted {
		return q
	}
	q.display = cmp.Or(q.display, q.text)
	q.text = bargeNote(q.heard) + "\n\n" + q.text
	return q
}

// takeCut moves the session's barge-in mark, with the words the user had heard, onto message, so the note rides the message the user
// sent next and is committed with its admission. Requires r.mu.
func (r *run) takeCut(message *writing) {
	message.cut, message.byline.heard = r.cut, r.heard
	r.cut, r.heard = false, ""
	message.voiced = message.voice
}

// giveCut puts a barge-in mark back on the session when the message that took it was refused, so the next message carries it.
// Requires r.mu.
func (r *run) giveCut(message writing) {
	if message.cut {
		r.cut = true
		r.heard = cmp.Or(r.heard, message.byline.heard)
	}
}
