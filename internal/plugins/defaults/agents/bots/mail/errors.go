package mail

import (
	"errors"
	"fmt"
)

// What a refusal of the store is about, by which a caller tells one from another
type cause int

const (
	causeInvalid cause = iota
	causeNoDelivery
	causeTaken
	causeStale
	causeClosed
)

// What the store refuses with, in words a person reads. errors.Is tells what it is about by the values below, whatever its words
type Refusal struct {
	cause   cause
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Whether the target is a refusal about the same thing
func (r *Refusal) Is(target error) bool {
	other, ok := target.(*Refusal)
	return ok && other.cause == r.cause
}

// A refusal about the cause, in the words given
func refuse(about cause, format string, args ...any) *Refusal {
	return &Refusal{cause: about, Message: fmt.Sprintf(format, args...)}
}

// What the store refuses for, each matched by errors.Is whatever words the refusal at hand carries
var (
	// Something asked of the store is not well formed, such as an id or a message too long
	ErrInvalid = &Refusal{cause: causeInvalid, Message: "The messages of the bots can't take that as it is written."}
	// No delivery of the id is kept
	ErrNoDelivery = &Refusal{cause: causeNoDelivery, Message: "There is no message of that id. /bots messages lists the messages."}
	// A delivery of the id is kept that carries something else
	ErrTaken = &Refusal{cause: causeTaken, Message: "A message of that id is kept already, and it says something else. Send it under a " +
		"new id."}
	// The delivery moved on, or another icebath follows it, before the change asked of it was made
	ErrStale = &Refusal{cause: causeStale, Message: "The message changed first, so nothing was done. Look at how it stands, then try again."}
	// The store was closed as icebath stops
	ErrClosed = &Refusal{cause: causeClosed, Message: "icebath is stopping, so the messages of the bots are closed."}
)

// What a write or a read gives when another writer held the file for the whole lock wait: nothing was written, and the same call made a
// moment later goes through
var ErrBusy = errors.New("The messages of the bots are busy with another writer. Try again in a moment.")
