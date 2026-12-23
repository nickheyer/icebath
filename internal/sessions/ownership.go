package sessions

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Ownership tracks which live process owns each session; only the owning process can write to its transcript.
type Ownership interface {
	// Own claims id for the current process, returning *Elsewhere if another live process owns it. Takes over dead owners and transfers
	// their admissions atomically.
	Own(ctx context.Context, id string) error
	// Disown releases ownership of id.
	Disown(ctx context.Context, id string) error
	// Owned lists sessions in profile (or all profiles if empty) currently owned by a live process.
	Owned(ctx context.Context, profile string) ([]*sessionsv1.Session, error)
	// OwnedElsewhere counts sessions owned by other live processes, optionally filtered by profile and excluding subagents when top is true.
	OwnedElsewhere(ctx context.Context, profile string, top bool) (int, error)
}

// Owner identifies the process currently running a session and when it started.
type Owner struct {
	Process string
	Since   time.Time
}

// Elsewhere indicates a write was rejected because another live process owns the session. It matches fault.ErrTurnLeaseLost.
type Elsewhere struct {
	Session string
	Owner   running.Process
}

func (e *Elsewhere) Error() string {
	if e.Owner.Purpose == running.AsServer {
		return "This session is running on the server. Clone it to continue here."
	}
	if e.Owner.Started.IsZero() {
		return "This session is owned by another process and is read-only here. Clone it to continue."
	}
	return "This session is running in another program. Clone it to continue here."
}

// Unwrap returns a Connect failed-precondition error.
func (e *Elsewhere) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}

// Is reports whether target is fault.ErrTurnLeaseLost or a parent kind.
func (e *Elsewhere) Is(target error) bool { return fault.ErrTurnLeaseLost.Is(target) }

// Cause returns fault.CauseTurnLease.
func (e *Elsewhere) Cause() fault.Cause { return fault.CauseTurnLease }

// ErrNotOwned indicates a transcript write failed because this process does not own the session.
var ErrNotOwned = fault.ErrTurnLeaseLost.With("This session is not running here, so changes were not saved.")

// ErrNoProcess indicates the current process could not register itself in the settings folder process list.
var ErrNoProcess = fault.ErrUnavailable.With("This icebath server could not register itself in the settings folder and cannot run sessions. " +
	"Verify that the settings folder is writable, then restart icebath.")
