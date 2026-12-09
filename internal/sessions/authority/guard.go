package authority

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// GuardSubmit and GuardExecute are the member check operations that need the room task running. Every other operation also accepts a
// task that is stopping. An admission write checks GuardSubmit.
const (
	GuardSubmit  = "submit"
	GuardExecute = "execute"
)

// MemberGuard is the hosted room member check that a session write runs for an input a room member sends. The check passes while the
// member still sits in the room the caller knows, as a local member with the profile that answers for it, while the room is live and
// still hosted at the host and authority epoch the caller knows, and while the member home still matches the home that reached the
// member. With a room task it also needs that task at the same try, answered by the same member, and running, or stopping for an
// operation other than GuardSubmit and GuardExecute. The rooms store implements it over its own database, and each value carries the
// room, the member, the task and the epoch it checks.
//
// A session write that takes a guard calls Ready before its transaction begins and Hold inside the transaction, and runs release after
// the transaction commits or rolls back. The writers are taken in one order, the session store writer and then the rooms store writer,
// and no rooms write transaction calls the session store, so the order is never reversed.
type MemberGuard interface {
	// Ready opens the rooms store when it is not open yet, so the work of opening it never runs while the session store writer is
	// held. An error means the check cannot run, and the session write does not begin.
	Ready(ctx context.Context) error
	// Hold runs the member check for operation and, when the check passes, holds the rooms store writer until release runs, so no
	// revocation in the room commits between the check and the commit of the session write. A member the check refuses, also when the
	// fence of the rooms store refuses the authority epoch, is the MemberRefused refusal. Any other error is a failure of the rooms
	// store. Hold returns release only with a nil error, and the caller runs it once.
	Hold(ctx context.Context, operation string) (release func(), err error)
}

// MemberField and MemberDetail are the field and the detail of the permission_denied refusal for a room member that the member check
// refused.
const (
	MemberField  = "hosted_member"
	MemberDetail = "the room member may no longer send to this session"
)

// MemberRefused returns the permission_denied refusal for a room member that the member check refused. errors.Is matches every refusal
// with that reason, field and detail against it.
func MemberRefused() *fault.Refusal {
	return fault.Refuse(fault.ReasonPermissionDenied, MemberField, MemberDetail)
}
