package server

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// Reasons a same-account server refused this client across a boundary the account's identity does not cross.
const (
	// RefusedElevated means the server runs as administrator and this client does not.
	RefusedElevated = "server_elevated"
	// RefusedOtherSession means the server runs in another Windows logon session, such as a boot-time scheduled task.
	RefusedOtherSession = "server_other_session"
)

// RefusedOwner is this account's own server behind a boundary this client must not cross. Its message is the remedy.
type RefusedOwner struct {
	// RefusedElevated or RefusedOtherSession.
	Reason string
	PID    int
	Remedy string
}

func (r *RefusedOwner) Error() string {
	return r.Remedy
}

// session is a Windows logon session ID that may be unknown.
type session struct {
	id    uint32
	known bool
}

// classifyRefused decides from probed facts why a same-account server refused this client, or returns "" to keep the generic refusal.
// ownerElevated is nil when the owner's token could not be opened; from a client without elevation in the same session that refusal
// is itself the elevation boundary.
func classifyRefused(own, owner session, ownElevated bool, ownerElevated *bool) string {
	if own.known && owner.known && own.id != owner.id {
		return RefusedOtherSession
	}
	if ownElevated {
		return ""
	}
	if ownerElevated != nil && *ownerElevated || ownerElevated == nil && owner.known {
		return RefusedElevated
	}
	return ""
}

// refusedRemedy says what refused this client and what to do about it.
func refusedRemedy(reason string, pid int, owner session) string {
	if reason == RefusedElevated {
		return fmt.Sprintf("The running icebath server (PID %d) was started as administrator, so this process without elevation cannot reach "+
			"it. Stop it from an administrator prompt, then start icebath without elevation.", pid)
	}
	where := "another session"
	if owner.known {
		where = "session " + strconv.FormatUint(uint64(owner.id), 10)
	}
	return fmt.Sprintf("The running icebath server (PID %d) runs in another Windows logon session (%s), such as a boot-time scheduled task, "+
		"so this process cannot reach it. Stop it from an administrator prompt and let only one task start the server.", pid, where)
}

// administratorsSID is BUILTIN\Administrators, the default owner of what an elevated administrator creates.
const administratorsSID = "S-1-5-32-544"

// accessAllowed is ACCESS_ALLOWED_ACE_TYPE.
const accessAllowed = 0

// ace is one entry of a DACL.
type ace struct {
	kind byte
	sid  string
}

// pipeFacts are the Win32 facts a client reads about a control pipe's server.
type pipeFacts struct {
	ownSID string
	// Server process token user, empty when this client cannot open the process.
	processSID string
	// Pipe object's owner and DACL, read from the pipe handle, and whether they could be read.
	pipeRead bool
	owner    string
	aces     []ace
	pid      int
	// Elevation of this client and of the readable server token, nil when that probe failed.
	ownElevated    bool
	serverElevated *bool
	ownSession     session
	serverSession  session
}

var errPeerAccount = errors.New("The control channel peer belongs to another account.")

// judgePipeServer returns this client's subject when it may talk to the pipe's server, and refuses otherwise.
// A readable server process must run as this account, and a client without elevation never hands requests to an elevated server,
// whose tools would run with the full administrator token. An unreadable server process is never attached: the pipe object then says
// who made it, and an owner of this account or BUILTIN\Administrators with a DACL granting exactly this account is this account's
// elevated server, refused with a remedy. Any other pipe gets the generic refusal.
func judgePipeServer(f pipeFacts) (string, error) {
	var ownerElevated *bool
	elevated := true
	switch {
	case f.processSID != "":
		if f.processSID != f.ownSID {
			return "", errPeerAccount
		}
		serverElevated := f.serverElevated
		if serverElevated == nil {
			byOwner := f.pipeRead && f.owner == administratorsSID
			serverElevated = &byOwner
		}
		if f.ownElevated || !*serverElevated {
			return "sid:" + f.ownSID, nil
		}
		ownerElevated = &elevated
	case !f.pipeRead:
		return "", errors.New("The control channel peer could not be verified.")
	default:
		// The owner check carries the trust: no other account without administrator rights can set either owner. The DACL shape only
		// filters out pipes that are not the server's private kind.
		if f.owner != f.ownSID && f.owner != administratorsSID || !slices.Equal(f.aces, []ace{{kind: accessAllowed, sid: f.ownSID}}) {
			return "", errPeerAccount
		}
		if f.owner == administratorsSID {
			ownerElevated = &elevated
		}
	}
	reason := classifyRefused(f.ownSession, f.serverSession, f.ownElevated, ownerElevated)
	if reason == "" {
		return "", errors.New("The control channel peer could not be verified.")
	}
	return "", &RefusedOwner{Reason: reason, PID: f.pid, Remedy: refusedRemedy(reason, f.pid, f.serverSession)}
}

// ProbeRefusedOwner explains why the same-account server with pid refused this client, or returns false when no boundary explains it.
func ProbeRefusedOwner(pid int) (*RefusedOwner, bool) {
	own, owner, ownElevated, ownerElevated, ok := ownerFacts(pid)
	if !ok {
		return nil, false
	}
	reason := classifyRefused(own, owner, ownElevated, ownerElevated)
	if reason == "" {
		return nil, false
	}
	return &RefusedOwner{Reason: reason, PID: pid, Remedy: refusedRemedy(reason, pid, owner)}, true
}
