package sessions

import (
	"context"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Compression manages compacted transcripts and continuation session chains.
type Compression interface {
	// Compact folds active messages up to through and inserts replacement messages (recording absorbed UIDs on the first summary) in one transaction, optionally patching model settings.
	// If the transcript revision moved past revision, compaction succeeds only if held messages remain active and unchanged; otherwise it returns ErrStale.
	Compact(ctx context.Context, id string, through, revision int64, messages, held []*sessionsv1.Message, patch map[string]any) error
	// Continue closes the session for compression and starts a child continuation session inheriting unset model, settings, directory, surface, and profile fields.
	// Returns ErrStale on concurrent modification or fault.ErrCompressionPublishRefused if invalid.
	Continue(ctx context.Context, id string, revision int64, child *sessionsv1.Session, messages []*sessionsv1.Message) (*sessionsv1.Session, error)
	// Tip returns the newest continuation session ID in the chain, or id if none exists.
	Tip(ctx context.Context, id string) (string, error)
	// Lineage returns all session IDs in the compression chain containing id, oldest first.
	Lineage(ctx context.Context, id string) ([]string, error)
}

// TurnSegments returns the portion of the compression chain a turn covered. A later turn may already
// have continued past last when usage is read. If the chain is unavailable, only last is known.
func TurnSegments(ctx context.Context, store Compression, first, last string) []string {
	if last == "" {
		return nil
	}
	if first != last {
		if chain, err := store.Lineage(ctx, last); err == nil {
			start := 0
			if first != "" {
				start = slices.Index(chain, first)
			}
			if end := slices.Index(chain, last); start >= 0 && end >= start {
				return chain[start : end+1]
			}
		}
	}
	return []string{last}
}

// ErrStale indicates the session was modified concurrently during summarization, matching fault.ErrHeldRowRewritten and fault.ErrConflict.
var ErrStale = fault.ErrHeldRowRewritten.With("The session changed while it was being summarized.")
