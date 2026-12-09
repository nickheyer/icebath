package sessions

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Upkeep cleans up and maintains the store.
type Upkeep interface {
	Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error)
	Archive(ctx context.Context, filter *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error)
	// Stats reports how much the store keeps for the profile sessions, or for every profile when profile is empty, with the store size
	// and file path.
	Stats(ctx context.Context, profile string) (*sessionsv1.StatsResponse, error)
	// Maintain runs a task on the store and reports progress line by line. A task that other processes block by holding the store fails
	// with a HeldError when forcing the task can override them, and fails with a plain refusal when nothing can override them.
	Maintain(ctx context.Context, request *sessionsv1.MaintainRequest, progress Progress) error
}

// HeldError refuses a task that changes the store while other processes hold the store. Forcing the task overrides the refusal. errors.Is
// matches it against fault.ErrContention and the kinds above it.
type HeldError struct {
	Text string
}

func (e *HeldError) Error() string { return e.Text }

// Is reports whether target is fault.ErrContention or a kind above it.
func (e *HeldError) Is(target error) bool { return fault.ErrContention.Is(target) }

// Cause returns the locked bucket, because other processes hold the store.
func (e *HeldError) Cause() fault.Cause { return fault.CauseLocked }

// Unwrap returns the refusal as a connect error with the aborted code, which a client reads as a refusal that forcing the task overrides.
func (e *HeldError) Unwrap() error {
	return connect.NewError(connect.CodeAborted, e.Text)
}

// Unneeded is the result that Maintain returns for a task with nothing to do, because running the task would change nothing. It counts
// as a success, and its text is the line that reports the result. errors.Is matches it against fault.ErrPersistence, the family root.
type Unneeded struct {
	Text string
}

func (e *Unneeded) Error() string { return e.Text }

// Is reports whether target is fault.ErrPersistence.
func (e *Unneeded) Is(target error) bool { return fault.ErrPersistence.Is(target) }

// Cause returns the unknown bucket, because a task with nothing to do did not fail.
func (e *Unneeded) Cause() fault.Cause { return fault.CauseUnknown }
