package tui

import (
	"image"
	"time"
)

// Doing is a card that shows a session and reports what the session is doing, so a companion in the app, such as a pet, can react to
// the session.
type Doing interface {
	// Doing returns what the shown session does now and what last happened in it. The UI loop calls it.
	Doing() Activity
}

// Activity reports what a session does and what last happened in it.
type Activity struct {
	// Busy reports an active reply, Waiting reports that the session waits for the user to approve or answer, Tool reports a running tool
	// call, and Thinking reports that the session thinks before it writes.
	Busy, Waiting, Tool, Thinking bool
	// Ended is when the last reply ended well, and Finished reports whether that reply left every task on its task list done. Failed is
	// when a reply last failed. Said is when the user last sent the session a message from this window, and Message is the message text.
	// Last is when anything last happened in the session. A zero time means never.
	Ended    time.Time
	Finished bool
	Failed   time.Time
	Said     time.Time
	Message  string
	Last     time.Time
	// Spot is the screen cell that shows what the session does now, so a companion can look at it: the waiting approval or question, then
	// the composer while the user types, then the newest line while a reply is written. Spotted is false when no such cell exists.
	Spot    image.Point
	Spotted bool
}
