package sessions

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Upkeep manages pruning, archiving, stats, and store maintenance tasks.
type Upkeep interface {
	Prune(ctx context.Context, request *sessionsv1.PruneRequest) (*sessionsv1.PruneResponse, error)
	// PruneGuarded filters candidates through allow before writing, retaining the request's deletion and retention rules.
	PruneGuarded(ctx context.Context, request *sessionsv1.PruneRequest, allow func(id string) bool) (*sessionsv1.PruneResponse, error)
	Archive(ctx context.Context, filter *sessionsv1.Filter, dryRun bool) (*sessionsv1.ArchiveResponse, error)
	// Stats reports session and message counts, storage size, and file path for profile (or all profiles if empty).
	Stats(ctx context.Context, profile string) (*sessionsv1.StatsResponse, error)
	// Maintain executes a store maintenance task, streaming progress lines. Returns *HeldError if blocked by other processes when Force can
	// override them.
	Maintain(ctx context.Context, request *sessionsv1.MaintainRequest, progress Progress) error
}

// HeldError indicates a maintenance task was blocked by other processes holding the store (overridable with Force). Matches
// fault.ErrContention.
type HeldError struct {
	Text string
}

func (e *HeldError) Error() string { return e.Text }

// Is reports whether target is fault.ErrContention or a parent kind.
func (e *HeldError) Is(target error) bool { return fault.ErrContention.Is(target) }

// Cause returns fault.CauseLocked.
func (e *HeldError) Cause() fault.Cause { return fault.CauseLocked }

// Unwrap returns a Connect aborted error indicating Force can override the lock.
func (e *HeldError) Unwrap() error {
	return connect.NewError(connect.CodeAborted, e.Text)
}

// Unneeded indicates Maintain had no work to perform (treated as success). Matches fault.ErrPersistence.
type Unneeded struct {
	Text string
}

func (e *Unneeded) Error() string { return e.Text }

// Is reports whether target is fault.ErrPersistence.
func (e *Unneeded) Is(target error) bool { return fault.ErrPersistence.Is(target) }

// Cause returns fault.CauseUnknown.
func (e *Unneeded) Cause() fault.Cause { return fault.CauseUnknown }
