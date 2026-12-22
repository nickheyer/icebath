package mail

import (
	"errors"
	"fmt"
)

// cause classifies store refusal errors for errors.Is matching.
type cause int

const (
	causeInvalid cause = iota
	causeNoDelivery
	causeTaken
	causeStale
	causeClosed
)

// Refusal is a user-facing store error matched by cause via errors.Is.
type Refusal struct {
	cause   cause
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Is reports whether target is a Refusal with the same cause.
func (r *Refusal) Is(target error) bool {
	other, ok := target.(*Refusal)
	return ok && other.cause == r.cause
}

// refuse constructs a formatted Refusal for about.
func refuse(about cause, format string, args ...any) *Refusal {
	return &Refusal{cause: about, Message: fmt.Sprintf(format, args...)}
}

// Sentinel refusal errors returned by the mail store.
var (
	// ErrInvalid indicates a malformed ID or message payload.
	ErrInvalid = &Refusal{cause: causeInvalid, Message: "That bot message is not valid."}
	// ErrNoDelivery indicates no delivery exists for the given ID.
	ErrNoDelivery = &Refusal{cause: causeNoDelivery, Message: "No message exists with that ID. Run /bots messages to list messages."}
	// ErrTaken indicates the ID already belongs to a different message payload.
	ErrTaken = &Refusal{cause: causeTaken, Message: "A different message with that id already exists. Send it under a " +
		"new id."}
	// ErrStale indicates the delivery state or lease owner changed before the update.
	ErrStale = &Refusal{cause: causeStale, Message: "The message state changed before this update could apply. Check its status and try again."}
	// ErrClosed indicates the mail store was closed during shutdown.
	ErrClosed = &Refusal{cause: causeClosed, Message: "icebath is stopping, so the bot message store is closed. Try again once " +
		"icebath restarts."}
)

// ErrBusy indicates another process owned the database lock for the full wait timeout.
var ErrBusy = errors.New("The bot message store is busy with another writer. Try again in a moment.")
