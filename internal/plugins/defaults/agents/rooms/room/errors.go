package room

import "fmt"

// cause identifies the reason for a store refusal so callers can distinguish error categories.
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
	causeUncopied
)

// within returns the parent cause that errors.Is matches a specific cause against, and reports false when the cause has no parent.
func within(specific cause) (cause, bool) {
	switch specific {
	case causeExpired, causeUncopied:
		return causeNoRoom, true
	case causeFiles, causeMembersChanged:
		return causeChanged, true
	case causeNoFile, causeFileTaken, causeQuota, causeDamaged:
		return causeFile, true
	case causeReauthorize:
		return causeGrant, true
	case causeGap, causeMemberIdentity, causeMemberLead, causeMemberPeer:
		return causeInvalid, true
	case causeRegression:
		return causeAuthority, true
	case causeOwedFull:
		return causeFull, true
	}
	return 0, false
}

// Refusal is a user-facing store error. errors.Is matches it against sentinel errors by cause regardless of message text.
type Refusal struct {
	cause   cause
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Is reports whether target is a Refusal with the same cause or parent cause.
func (r *Refusal) Is(target error) bool {
	other, ok := target.(*Refusal)
	if !ok {
		return false
	}
	if other.cause == r.cause {
		return true
	}
	wider, ok := within(r.cause)
	return ok && wider == other.cause
}

// refuse returns a Refusal with the given cause and formatted message.
func refuse(about cause, format string, args ...any) *Refusal {
	return &Refusal{cause: about, Message: fmt.Sprintf(format, args...)}
}

// Sentinel errors below match any Refusal with the corresponding cause via errors.Is.
var (
	// ErrInvalid refuses a malformed request, such as an invalid ID or payload.
	ErrInvalid = &Refusal{cause: causeInvalid, Message: "Invalid room request."}
	// ErrNoRoom refuses a request for a missing room, or a disbanded room when an active room is required.
	ErrNoRoom = &Refusal{cause: causeNoRoom, Message: "Room not found. Use /rooms to list available rooms."}
	// ErrExpired refuses a request for a disbanded room with a purged log. Counts as ErrNoRoom.
	ErrExpired = &Refusal{cause: causeExpired, Message: "That room was disbanded and its log has expired. Its ID cannot be reused."}
	// ErrUncopied refuses a request for a copied room that this icebath removed, with the words that say why. Counts as ErrNoRoom.
	ErrUncopied = &Refusal{cause: causeUncopied, Message: "This icebath no longer keeps its copy of that room."}
	// ErrRoomTaken refuses a room ID that belongs to another room, a room on another host, or a disbanded room.
	ErrRoomTaken = &Refusal{cause: causeRoomTaken, Message: "A room with that ID already exists. Choose another ID."}
	// ErrEventTaken refuses an event ID that the log already uses for different content.
	ErrEventTaken = &Refusal{cause: causeEventTaken, Message: "The room already contains a different event with that ID. Use a new event ID."}
	// ErrChanged refuses a write fenced on a log position that advanced before the write.
	ErrChanged = &Refusal{cause: causeChanged, Message: "The room changed before this update was written. Reopen the room and try again."}
	// ErrFiles refuses a message when attached files do not match its manifest. Counts as ErrChanged.
	ErrFiles = &Refusal{cause: causeFiles, Message: "The message files changed before the message was written. Reattach them and resend."}
	// ErrAuthority refuses a write when the caller's host or epoch no longer matches the room.
	ErrAuthority = &Refusal{cause: causeAuthority, Message: "Another icebath instance now hosts this room, so this instance cannot modify it."}
	// ErrFull refuses an event when the room or store has reached its event storage limit.
	ErrFull = &Refusal{cause: causeFull, Message: "Room storage on this computer is full. Disband an unused room and try again."}
	// ErrLeaseHeld refuses a lease while another icebath process holds it.
	ErrLeaseHeld = &Refusal{cause: causeLeaseHeld, Message: "Another icebath instance is running this room's replies."}
	// ErrStaleLease refuses a lease that moved to another holder, was released, or expired.
	ErrStaleLease = &Refusal{cause: causeStaleLease, Message: "This icebath instance no longer holds the lease for this room's replies."}
	// ErrNoTask refuses a task ID not found in the room.
	ErrNoTask = &Refusal{cause: causeNoTask, Message: "Reply task not found in this room. Reopen the room to refresh."}
	// ErrTaskTaken refuses a task ID or turn already assigned to different work or settled differently.
	ErrTaskTaken = &Refusal{cause: causeTaskTaken, Message: "The room already has a different task for that reply."}
	// ErrStaleTask refuses a change fenced on a task state that changed first.
	ErrStaleTask = &Refusal{cause: causeStaleTask, Message: "The reply changed before this update, so no changes were made. Reopen the room to refresh."}
	// ErrTransition refuses a task transition disallowed in its current state.
	ErrTransition = &Refusal{cause: causeTransition, Message: "The reply cannot perform that action in its current state. Reopen the room to refresh."}
	// ErrNoAsk refuses an approval answer when no matching prompt is pending.
	ErrNoAsk = &Refusal{cause: causeNoAsk, Message: "That approval prompt is no longer pending. Reopen the room to refresh."}
	// ErrFile refuses an invalid room file or message file list.
	ErrFile = &Refusal{cause: causeFile, Message: "The file cannot be stored in this room."}
	// ErrNoFile refuses a missing file, an expired file, or a file restricted to another recipient. Counts as ErrFile.
	ErrNoFile = &Refusal{cause: causeNoFile, Message: "File not found in this room."}
	// ErrFileTaken refuses an upload or file already bound to different bytes or another message. Counts as ErrFile.
	ErrFileTaken = &Refusal{cause: causeFileTaken, Message: "That file is already attached to something else."}
	// ErrQuota refuses a file when the room or store file quota is full. Counts as ErrFile.
	ErrQuota = &Refusal{cause: causeQuota, Message: "The room file quota is full. Disband an unused room and try again."}
	// ErrDamaged refuses a stored file when its bytes no longer match its stored digest. Counts as ErrFile.
	ErrDamaged = &Refusal{cause: causeDamaged, Message: "The stored room file is corrupt and could not be read."}
	// ErrClosed refuses requests after the store closes for shutdown.
	ErrClosed = &Refusal{cause: causeClosed, Message: "icebath is shutting down, so rooms are closed."}
	// ErrGrant refuses a remote room seat grant that was not issued here, expired, or does not have permission.
	ErrGrant = &Refusal{cause: causeGrant, Message: "The room seat grant is invalid. Re-invite the member."}
	// ErrReauthorize refuses a revoked grant or a seat reassigned to a newer host. Counts as ErrGrant.
	ErrReauthorize = &Refusal{cause: causeReauthorize, Message: "The room seat has been reassigned. Re-invite the member."}
	// ErrGap refuses a shared room page that does not sequentially follow the local log. Counts as ErrInvalid.
	ErrGap = &Refusal{cause: causeGap, Message: "The received room events do not follow the local log sequentially."}
	// ErrRegression refuses a shared room page or host older than the local copy. Counts as ErrAuthority.
	ErrRegression = &Refusal{cause: causeRegression, Message: "The room is hosted at a newer epoch than the received epoch."}
	// ErrNoShare refuses a peer when the room is not shared with that peer.
	ErrNoShare = &Refusal{cause: causeNoShare, Message: "The room is not shared with that peer. Use /rooms peers to list shares."}
	// ErrReplica refuses a mutation to a local replica of a room hosted by another icebath instance.
	ErrReplica = &Refusal{cause: causeReplica, Message: "This room is hosted by another icebath instance, which handles all updates."}
	// ErrOwner refuses a room owner claim or transport binding owned by someone else.
	ErrOwner = &Refusal{cause: causeOwner, Message: "This room belongs to another owner."}
	// ErrHeldGrants refuses Disband while the room still has pending member grant revocations.
	ErrHeldGrants = &Refusal{cause: causeHeldGrants, Message: "This room still has member grants pending revocation. Try disbanding again shortly."}
	// ErrOwedFull refuses a grant revocation when the member or global revocation queue is full. Counts as ErrFull.
	ErrOwedFull = &Refusal{cause: causeOwedFull, Message: "Too many member grant revocations are queued. Try again after they complete."}
	// ErrProbe refuses a non-blocking ownership check when the database cannot be read without waiting.
	ErrProbe = &Refusal{cause: causeProbe, Message: "Room ownership cannot be checked right now. Try again shortly."}
	// ErrMembersBusy refuses a roster edit while room work is in progress.
	ErrMembersBusy = &Refusal{cause: causeMembersBusy, Message: "Finish the current room work before editing members."}
	// ErrMembersChanged refuses a roster edit fenced on a stale revision or log position. Counts as ErrChanged.
	ErrMembersChanged = &Refusal{cause: causeMembersChanged, Message: "This room changed. Reopen the member list and try again."}
	// ErrMemberIdentity refuses a roster edit that modifies an existing member or reuses a former member's handle or ID. Counts as ErrInvalid.
	ErrMemberIdentity = &Refusal{cause: causeMemberIdentity, Message: "Existing member identities cannot be changed."}
	// ErrMemberLead refuses a roster edit that removes the room lead. Counts as ErrInvalid.
	ErrMemberLead = &Refusal{cause: causeMemberLead, Message: "Change the room lead before removing that member."}
	// ErrMemberPeer refuses a roster edit that adds or removes a remote member from another icebath instance. Counts as ErrInvalid.
	ErrMemberPeer = &Refusal{cause: causeMemberPeer, Message: "A remote member from another icebath instance can only be added when creating the room."}
)
