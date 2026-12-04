package tui

import (
	"image"
	"time"
)

// Card that shows a session at work, which says what the session is doing, so what keeps the user company in the app, such as a pet,
// reacts to it
type Doing interface {
	// What the session shown does now and what last happened in it, read on the UI loop
	Doing() Activity
}

// What a session does and what last happened in it
type Activity struct {
	// A reply is under way, it waits on the user for an approval or an answer, a tool it called is at work, it thinks before it writes
	Busy, Waiting, Tool, Thinking bool
	// When its last reply ended well and whether it left every task of its list done, when one failed, when the user last sent it a
	// message from this window and what that said, and when anything last happened in it. Zero for never
	Ended    time.Time
	Finished bool
	Failed   time.Time
	Said     time.Time
	Message  string
	Last     time.Time
	// Cell of the screen where what it does shows now, which what keeps the user company may look at: the approval or the question
	// that waits, otherwise the composer while the user types, otherwise the newest line while a reply is written. Spotted false for none
	Spot    image.Point
	Spotted bool
}
