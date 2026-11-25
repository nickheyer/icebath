package room

import "fmt"

// What a refusal of the store is about, by which a caller tells one from another
type cause int

const (
	causeInvalid cause = iota
	causeNoRoom
	causeExpired
	causeRoomTaken
	causeEventTaken
	causeChanged
	causeFiles
	causeAuthority
	causeFull
	causeLeaseHeld
	causeStaleLease
	causeNoTask
	causeTaskTaken
	causeStaleTask
	causeTransition
	causeNoAsk
	causeFile
	causeNoFile
	causeFileTaken
	causeQuota
	causeDamaged
	causeClosed
	causeGrant
	causeReauthorize
	causeGap
	causeRegression
	causeNoShare
	causeReplica
)

// Causes that are a kind of another: the history of a room that is gone is a room that is not there, files of a message that moved are
// a room that changed, and what is wrong with one file of a room is a refusal of its files
var within = map[cause]cause{causeExpired: causeNoRoom, causeFiles: causeChanged, causeNoFile: causeFile, causeFileTaken: causeFile,
	causeQuota: causeFile, causeDamaged: causeFile, causeReauthorize: causeGrant, causeGap: causeInvalid, causeRegression: causeAuthority}

// What the store refuses with, in words a person reads. errors.Is tells what it is about by the values below, whatever its words
type Refusal struct {
	cause   cause
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Whether the target is a refusal about the same thing, or about what this one is a kind of
func (r *Refusal) Is(target error) bool {
	other, ok := target.(*Refusal)
	if !ok {
		return false
	}
	if other.cause == r.cause {
		return true
	}
	wider, ok := within[r.cause]
	return ok && wider == other.cause
}

// A refusal about the cause, in the words given
func refuse(about cause, format string, args ...any) *Refusal {
	return &Refusal{cause: about, Message: fmt.Sprintf(format, args...)}
}

// What the store refuses for, each matched by errors.Is whatever words the refusal at hand carries
var (
	// Something asked of the store is not well formed, such as an id or a payload
	ErrInvalid = &Refusal{cause: causeInvalid, Message: "The rooms can't take that as it is written."}
	// The room is not there, or was disbanded where a room that lives is asked for
	ErrNoRoom = &Refusal{cause: causeNoRoom, Message: "There is no such room. /rooms lists the rooms."}
	// The room was disbanded and its log removed; a kind of ErrNoRoom
	ErrExpired = &Refusal{cause: causeExpired, Message: "That room was disbanded and its log is gone. Its id is never used again."}
	// A room of the id is there with another name, other members or another host, or the id was a disbanded room's
	ErrRoomTaken = &Refusal{cause: causeRoomTaken, Message: "A room of that id is there already. Give the new room another id."}
	// An event of the id is in the log saying something else
	ErrEventTaken = &Refusal{cause: causeEventTaken, Message: "The room holds an event of that id that says something else. Send it under " +
		"a new id."}
	// The log moved on before an event fenced on where it stood was written
	ErrChanged = &Refusal{cause: causeChanged, Message: "The room changed before that was written. Open the room again, then try again."}
	// The files of a message are not committed to it as its manifest says; a kind of ErrChanged
	ErrFiles = &Refusal{cause: causeFiles, Message: "The files of the message changed before it was written. Attach them again, then send " +
		"the message again."}
	// Another icebath hosts the room at another epoch than the caller's
	ErrAuthority = &Refusal{cause: causeAuthority, Message: "Another icebath hosts this room now, so this one can't change it."}
	// The room or the store keeps no more events
	ErrFull = &Refusal{cause: causeFull, Message: "The rooms of this computer are full. Disband a room you no longer need, then try again."}
	// Another run of icebath holds the lease of the room
	ErrLeaseHeld = &Refusal{cause: causeLeaseHeld, Message: "Another icebath runs the replies of this room now."}
	// The lease a worker presents is no longer the room's, was released or ran out
	ErrStaleLease = &Refusal{cause: causeStaleLease, Message: "This icebath no longer runs the replies of the room, so it left them to the " +
		"one that does."}
	// No task of the id is in the room
	ErrNoTask = &Refusal{cause: causeNoTask, Message: "There is no such reply waiting in the room. Open the room again to see what waits."}
	// A task of the id or of the turn is there with other work, or was settled another way
	ErrTaskTaken = &Refusal{cause: causeTaskTaken, Message: "The room holds that reply already with other work."}
	// The task moved on before the change fenced on how it stood was made
	ErrStaleTask = &Refusal{cause: causeStaleTask, Message: "The reply changed first, so nothing was done. Open the room again to see how " +
		"it stands."}
	// The task can't make the move from the state it is in
	ErrTransition = &Refusal{cause: causeTransition, Message: "The reply can't do that as it stands. Open the room again to see how it " +
		"stands."}
	// No approval of the member waits, or it waits on another request
	ErrNoAsk = &Refusal{cause: causeNoAsk, Message: "That approval is no longer waiting. Open the room again to see what waits."}
	// Something is wrong with a file of a room or the list of the files of a message
	ErrFile = &Refusal{cause: causeFile, Message: "The file can't be kept in the room as it is."}
	// The file is not in the room, is past its time or is not for who asks; a kind of ErrFile
	ErrNoFile = &Refusal{cause: causeNoFile, Message: "There is no such file in the room."}
	// The upload or the file is bound already to other bytes or another message; a kind of ErrFile
	ErrFileTaken = &Refusal{cause: causeFileTaken, Message: "That file is kept already as part of something else."}
	// The room or the store keeps no more files; a kind of ErrFile
	ErrQuota = &Refusal{cause: causeQuota, Message: "The room keeps no more files. Disband a room you no longer need, then try again."}
	// The bytes kept of a file are not the ones it was stored with; a kind of ErrFile
	ErrDamaged = &Refusal{cause: causeDamaged, Message: "The file kept in the room is damaged, so it was not read."}
	// The store was closed as icebath stops
	ErrClosed = &Refusal{cause: causeClosed, Message: "icebath is stopping, so the rooms are closed."}
	// A grant of a seat in a room of another icebath is not one this icebath issued, is past its time or does not allow what is asked
	ErrGrant = &Refusal{cause: causeGrant, Message: "The grant of the seat in the room is not valid. Seat the member again."}
	// The grant was revoked, or a newer host of the room holds the seat; a kind of ErrGrant
	ErrReauthorize = &Refusal{cause: causeReauthorize, Message: "The seat in the room was given to its host again since. Seat the member " +
		"again."}
	// A page of a room shared with this icebath does not follow what is kept of it; a kind of ErrInvalid
	ErrGap = &Refusal{cause: causeGap, Message: "The events sent of the room do not follow those kept here."}
	// A page or a host of a room is older than what is kept of it; a kind of ErrAuthority
	ErrRegression = &Refusal{cause: causeRegression, Message: "The room is hosted at a later epoch than the one that was sent."}
	// The room is not shared with that peer
	ErrNoShare = &Refusal{cause: causeNoShare, Message: "The room is not shared with that peer. /rooms peers lists the peers it is shared " +
		"with."}
	// The room here is a copy of a room another icebath hosts, which that icebath changes
	ErrReplica = &Refusal{cause: causeReplica, Message: "This room is hosted by another icebath, which takes what is done to it."}
)
