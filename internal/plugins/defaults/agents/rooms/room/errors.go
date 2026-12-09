package room

import "fmt"

// cause identifies what a store refusal is about, so a caller can tell refusals apart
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
	causeOwner
	causeHeldGrants
	causeOwedFull
	causeProbe
	causeMembersBusy
	causeMembersChanged
	causeMemberIdentity
	causeMemberLead
	causeMemberPeer
)

// within maps a cause to the wider cause it belongs to. Expired room history counts as a missing room, moved message files and a
// roster that changed count as a changed room, a problem with one room file counts as a file refusal, a full revoke queue counts as
// full storage, and a roster edit that breaks a seat rule counts as an invalid request
var within = map[cause]cause{causeExpired: causeNoRoom, causeFiles: causeChanged, causeNoFile: causeFile, causeFileTaken: causeFile,
	causeQuota: causeFile, causeDamaged: causeFile, causeReauthorize: causeGrant, causeGap: causeInvalid, causeRegression: causeAuthority,
	causeOwedFull: causeFull, causeMembersChanged: causeChanged, causeMemberIdentity: causeInvalid, causeMemberLead: causeInvalid,
	causeMemberPeer: causeInvalid}

// Refusal is a store refusal in words a user reads. errors.Is matches it against the sentinels below by cause, regardless of the words
// it carries
type Refusal struct {
	cause   cause
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Is reports whether the target is a refusal with the same cause, or with the wider cause this refusal belongs to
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

// refuse returns a refusal with the cause and the given words
func refuse(about cause, format string, args ...any) *Refusal {
	return &Refusal{cause: about, Message: fmt.Sprintf(format, args...)}
}

// The sentinels below each match every store refusal with their cause through errors.Is, regardless of the words the refusal carries
var (
	// ErrInvalid refuses a malformed request, such as a bad id or payload
	ErrInvalid = &Refusal{cause: causeInvalid, Message: "That room request is not valid."}
	// ErrNoRoom refuses a request for a missing room, or for a disbanded room when the request needs a live room
	ErrNoRoom = &Refusal{cause: causeNoRoom, Message: "There is no such room. /rooms lists the rooms."}
	// ErrExpired refuses a request for a disbanded room with a removed log. It counts as ErrNoRoom
	ErrExpired = &Refusal{cause: causeExpired, Message: "That room was disbanded and its log is gone. Its id is never used again."}
	// ErrRoomTaken refuses a room id that belongs to another room, a room on another host, or a disbanded room
	ErrRoomTaken = &Refusal{cause: causeRoomTaken, Message: "A room with that id already exists. Give the new room another id."}
	// ErrEventTaken refuses an event id that the log already uses for different content
	ErrEventTaken = &Refusal{cause: causeEventTaken, Message: "The room already has a different event with that id. Send it under " +
		"a new id."}
	// ErrChanged refuses a write fenced on a log position that moved before the write
	ErrChanged = &Refusal{cause: causeChanged, Message: "The room changed before that was written. Open the room again, then try again."}
	// ErrFiles refuses a message with files that its manifest does not match. It counts as ErrChanged
	ErrFiles = &Refusal{cause: causeFiles, Message: "The message's files changed before it was written. Attach them again, then send " +
		"the message again."}
	// ErrAuthority refuses a write when the host or the epoch that the caller gives no longer matches the room
	ErrAuthority = &Refusal{cause: causeAuthority, Message: "Another icebath hosts this room now, so this one can't change it."}
	// ErrFull refuses an event when the room or the store has no space left for events
	ErrFull = &Refusal{cause: causeFull, Message: "This computer's room storage is full. Disband a room you no longer need, then try again."}
	// ErrLeaseHeld refuses a lease while another icebath run has it
	ErrLeaseHeld = &Refusal{cause: causeLeaseHeld, Message: "Another icebath is running this room's replies."}
	// ErrStaleLease refuses a lease that moved to another holder, was released, or ran out
	ErrStaleLease = &Refusal{cause: causeStaleLease, Message: "This icebath no longer runs the room's replies, so it left them to the " +
		"current runner."}
	// ErrNoTask refuses a task id that the room does not have
	ErrNoTask = &Refusal{cause: causeNoTask, Message: "There is no such reply waiting in the room. Open the room again to see what waits."}
	// ErrTaskTaken refuses a task id or turn that the room already has with other work, or that settled another way
	ErrTaskTaken = &Refusal{cause: causeTaskTaken, Message: "The room holds that reply already with other work."}
	// ErrStaleTask refuses a change fenced on a task state that moved before the change
	ErrStaleTask = &Refusal{cause: causeStaleTask, Message: "The reply changed first, so nothing was done. Reopen the room to refresh " +
		"it."}
	// ErrTransition refuses a task move that the current task state does not allow
	ErrTransition = &Refusal{cause: causeTransition, Message: "The reply can't do that in its current state. Reopen the room to refresh " +
		"it."}
	// ErrNoAsk refuses an approval answer when no approval waits for the member, or a different request waits
	ErrNoAsk = &Refusal{cause: causeNoAsk, Message: "That approval is no longer waiting. Open the room again to see what waits."}
	// ErrFile refuses a bad room file or a bad message file list
	ErrFile = &Refusal{cause: causeFile, Message: "The file can't be stored in the room."}
	// ErrNoFile refuses a missing file, an expired file, or a file meant for another reader. It counts as ErrFile
	ErrNoFile = &Refusal{cause: causeNoFile, Message: "There is no such file in the room."}
	// ErrFileTaken refuses an upload or file already bound to other bytes or another message. It counts as ErrFile
	ErrFileTaken = &Refusal{cause: causeFileTaken, Message: "That file is kept already as part of something else."}
	// ErrQuota refuses a file when the room or the store has no space left for files. It counts as ErrFile
	ErrQuota = &Refusal{cause: causeQuota, Message: "The room keeps no more files. Disband a room you no longer need, then try again."}
	// ErrDamaged refuses a stored file with bytes that no longer match the stored digest. It counts as ErrFile
	ErrDamaged = &Refusal{cause: causeDamaged, Message: "The file kept in the room is damaged, so it was not read."}
	// ErrClosed refuses every request after the store closed for shutdown
	ErrClosed = &Refusal{cause: causeClosed, Message: "icebath is stopping, so the rooms are closed."}
	// ErrGrant refuses a seat grant for a room on another icebath when this icebath did not issue it, it expired, or it does not allow
	// the request
	ErrGrant = &Refusal{cause: causeGrant, Message: "The room seat grant is not valid. Seat the member again."}
	// ErrReauthorize refuses a revoked grant, or a seat that now belongs to a newer room host. It counts as ErrGrant
	ErrReauthorize = &Refusal{cause: causeReauthorize, Message: "The seat in the room was given to its host again since. Seat the member " +
		"again."}
	// ErrGap refuses a page from a shared room that does not continue the local copy. It counts as ErrInvalid
	ErrGap = &Refusal{cause: causeGap, Message: "The room events sent do not continue the local log."}
	// ErrRegression refuses a page or a room host older than the local copy. It counts as ErrAuthority
	ErrRegression = &Refusal{cause: causeRegression, Message: "The room is hosted at a later epoch than the one that was sent."}
	// ErrNoShare refuses a peer when the room has no share with that peer
	ErrNoShare = &Refusal{cause: causeNoShare, Message: "The room is not shared with that peer. /rooms peers lists its shares."}
	// ErrReplica refuses a change to a local copy of a room that another icebath hosts, because that icebath makes the changes
	ErrReplica = &Refusal{cause: causeReplica, Message: "This room is hosted by another icebath, which takes what is done to it."}
	// ErrOwner refuses a room owner claim or a transport binding when the stored owner or binding belongs to someone else
	ErrOwner = &Refusal{cause: causeOwner, Message: "This room belongs to another owner, so the request was refused."}
	// ErrHeldGrants refuses Disband while the room still holds member grants that need revoking. The caller revokes them, then tries
	// Disband again
	ErrHeldGrants = &Refusal{cause: causeHeldGrants, Message: "This room still has member grants to revoke. Try Disband again in a " +
		"moment."}
	// ErrOwedFull refuses a grant revoke when the queue for its member or the whole queue is full. It counts as ErrFull
	ErrOwedFull = &Refusal{cause: causeOwedFull, Message: "Too many member grant revokes are waiting. Try again once they finish."}
	// ErrProbe refuses a quick ownership check when the rooms file can't be read without waiting
	ErrProbe = &Refusal{cause: causeProbe, Message: "Room ownership can't be checked right now. Try again in a moment."}
	// ErrMembersBusy refuses a roster edit while the room still has work in progress
	ErrMembersBusy = &Refusal{cause: causeMembersBusy, Message: "Finish the current room work before editing members."}
	// ErrMembersChanged refuses a roster edit fenced on a revision or log position that moved before the edit. It counts as ErrChanged
	ErrMembersChanged = &Refusal{cause: causeMembersChanged, Message: "This room changed. Open its members again and try again."}
	// ErrMemberIdentity refuses a roster edit that changes a kept member or reuses a former member's handle or id for a different
	// member. It counts as ErrInvalid
	ErrMemberIdentity = &Refusal{cause: causeMemberIdentity, Message: "Existing member identities must be kept unchanged."}
	// ErrMemberLead refuses a roster edit that removes the member that leads the room. It counts as ErrInvalid
	ErrMemberLead = &Refusal{cause: causeMemberLead, Message: "Change the room's lead before removing it."}
	// ErrMemberPeer refuses a roster edit that adds or removes a member from another icebath. It counts as ErrInvalid
	ErrMemberPeer = &Refusal{cause: causeMemberPeer, Message: "A member from another icebath can only join when the room is created."}
)
