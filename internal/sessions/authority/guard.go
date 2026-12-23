package authority

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// GuardSubmit and GuardExecute require the target room task to be running; other operations also allow a stopping task.
const (
	GuardSubmit  = "submit"
	GuardExecute = "execute"
)

// MemberGuard verifies hosted room membership, host authority epoch, and task state during session writes for room member inputs.
// Session writes call Ready before opening a transaction, Hold inside it, and release after commit or rollback to preserve lock ordering.
type MemberGuard interface {
	// Ready opens the rooms store before the session write transaction begins, avoiding lock-order inversion.
	Ready(ctx context.Context) error
	// Hold checks room membership for operation and retains the rooms store write lock until release is called.
	// Rejected members return MemberRefused.
	Hold(ctx context.Context, operation string) (release func(), err error)
}

// MemberField and MemberDetail identify the permission_denied refusal returned when room membership verification fails.
const (
	MemberField  = "hosted_member"
	MemberDetail = "the room member may no longer send to this session"
)

// MemberRefused returns the permission_denied refusal for a rejected room member.
func MemberRefused() *fault.Refusal {
	return fault.Refuse(fault.ReasonPermissionDenied, MemberField, MemberDetail)
}
