package sessions

import "errors"

// What a stream of a task that ends before its last message is told as, such as when the server stopped in the middle of it
var ErrCut = errors.New("The server stopped before it finished. Try again.")

// How a line a task of a store tells reads, which whoever shows it marks it by
type Tone int

const (
	// Said as it is
	ToneSaid Tone = iota
	// What went well
	ToneGood
	// A warning
	ToneWarn
	// What went wrong
	ToneBad
)

// Told each line of a task as it goes, in its tone
type Progress func(line string, tone Tone)
