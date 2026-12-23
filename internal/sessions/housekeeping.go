package sessions

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ListWait is the maximum busy wait when reading session list revision or digest.
const ListWait = 50 * time.Millisecond

// Housekeeping estimates and sweeps stale sessions, tracks list change tokens, compacts settled results, and checks export limits.
type Housekeeping interface {
	// Estimate calculates prunable session counts and stored message bytes before deletion.
	Estimate(ctx context.Context, request *sessionsv1.PruneRequest, whole bool) (*sessionsv1.PruneEstimate, error)
	// CountPrune counts prunable, active-skipped, and pinned-skipped conversations for a prune filter.
	CountPrune(ctx context.Context, f *sessionsv1.Filter) (*sessionsv1.PruneCounts, error)
	// Sweep deletes or dry-run lists stale empty sessions after 24 hours of inactivity.
	Sweep(ctx context.Context, request *sessionsv1.SweepRequest) (*sessionsv1.SweepResponse, error)
	// ListRevision returns the session list revision and schema cookie within wait, or kept=false if unsupported.
	ListRevision(ctx context.Context, wait time.Duration) (revision, cookie int64, kept bool, err error)
	// ListDigest returns the listed column names and a 16-byte digest across all sessions ordered by ID.
	ListDigest(ctx context.Context, wait time.Duration) (fields []string, digest []byte, err error)
	// CompactSettled compacts a batch of settled admission result transcripts past the retry horizon, returning the count compacted.
	CompactSettled(ctx context.Context) (int, error)
	// ExportSafe counts stored messages in a session up to most+1 and fails with *fault.ExportTooLarge if exceeded.
	ExportSafe(ctx context.Context, id string, most int64) (int64, error)
}

// Reclaim estimates the sessions and database bytes reclaimed by pruning old sessions.
type Reclaim struct {
	// Prunable is the number of prunable sessions, and Total is the total session count.
	Prunable, Total int64
	// Bytes is the estimated database file space occupied by prunable sessions' messages.
	Bytes int64
}

// Reclaimable estimates reclaimable space before cutoff by weighting file size by prunable message bytes.
func Reclaimable(ctx context.Context, store Store, cutoff time.Time, size int64) (Reclaim, error) {
	// Auto-prune includes archived sessions.
	estimate, err := store.Estimate(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestamppb.New(cutoff),
		IncludeArchived: true}, Estimate: true}, true)
	if err != nil {
		return Reclaim{}, err
	}
	out := Reclaim{Prunable: estimate.GetPrunable(), Total: estimate.GetTotal()}
	// Clamp total bytes so estimated reclaimed bytes never exceed the file size.
	if total := max(estimate.GetTotalBytes(), estimate.GetPrunableBytes()); total > 0 && size > 0 {
		out.Bytes = int64(float64(size) * float64(estimate.GetPrunableBytes()) / float64(total))
	}
	return out, nil
}
