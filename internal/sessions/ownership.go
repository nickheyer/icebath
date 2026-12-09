package sessions

import (
	"context"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Ownership decides which process runs each session. One live process at a time owns a session, and only that process writes its
// transcript.
type Ownership interface {
	// Own takes the session for this process. It fails with *Elsewhere while another live process has the session. Own takes over a
	// session from a dead owner and moves its admissions to this process in the same transaction.
	Own(ctx context.Context, id string) error
	// Disown releases the session.
	Disown(ctx context.Context, id string) error
	// Owned lists the profile sessions that a live process runs. An empty profile covers every profile.
	Owned(ctx context.Context, profile string) ([]*sessionsv1.Session, error)
	// OwnedElsewhere counts sessions that other live processes run, without subagents when top is set.
	// A profile narrows the count to that profile.
	OwnedElsewhere(ctx context.Context, profile string, top bool) (int, error)
}

// Owner identifies the process that runs a session now, and since when.
type Owner struct {
	Process string
	Since   time.Time
}

// Elsewhere refuses a write to a session that another live process runs. errors.Is matches it against fault.ErrTurnLeaseLost and the kinds
// above it, so fault.GuardRefusal reports it and fault.Busy turns it into the session_busy refusal.
type Elsewhere struct {
	Session string
	Owner   running.Process
}

func (e *Elsewhere) Error() string {
	if e.Owner.Purpose == running.AsServer {
		return "The server runs this session. Clone it to continue here."
	}
	if e.Owner.Started.IsZero() {
		return "This session belongs to another process and is read-only here. Clone it to continue here."
	}
	return "This session is running in another terminal. Clone it to continue here."
}

// Unwrap returns the refusal as a connect error with the failed precondition code.
func (e *Elsewhere) Unwrap() error {
	return connect.NewError(connect.CodeFailedPrecondition, e.Error())
}

// Is reports whether target is fault.ErrTurnLeaseLost or a kind above it.
func (e *Elsewhere) Is(target error) bool { return fault.ErrTurnLeaseLost.Is(target) }

// Cause returns the turn lease bucket, because another process holds the session turn.
func (e *Elsewhere) Cause() fault.Cause { return fault.CauseTurnLease }

// ErrNotOwned refuses a transcript write to a session that this process does not run. It has the kind fault.ErrTurnLeaseLost, because
// the writer lost its claim on the session turn.
var ErrNotOwned = fault.ErrTurnLeaseLost.With("This session is not running here, so nothing was saved to it.")

// ErrNoProcess refuses to run a session in a process that could not record itself in the process list for the settings folder. It has the
// kind fault.ErrUnavailable.
var ErrNoProcess = fault.ErrUnavailable.With("This terminal could not record itself in the settings folder, so it can't run sessions. " +
	"Check that the settings folder is writable, then start icebath again.")
