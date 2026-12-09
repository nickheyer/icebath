package sessions

import (
	"context"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ListWait is how long a read of the session list stamp waits for another process's lock, so a busy store never holds up a list
// (upstream busy_timeout_s=0.05 of session_projection_revision and session_projection_digest, tui_gateway/change_watcher.py:301,306)
const ListWait = 50 * time.Millisecond

// Housekeeping measures what a prune would take, sweeps the empty sessions left behind, stamps the session list and compacts the results
// that settled inputs keep.
type Housekeeping interface {
	// Estimate measures, before anything is deleted, what the prune of the request would delete: how many sessions it takes and the
	// stored bytes of their messages, beside every session and every stored message byte of the store, the bytes only when it takes a
	// session. With whole it counts every session of each conversation the prune takes, as the prune deletes them, and without it the
	// newest session of each. A filter that takes owned sessions is refused as the prune refuses it.
	Estimate(ctx context.Context, request *sessionsv1.PruneRequest, whole bool) (*sessionsv1.PruneEstimate, error)
	// CountPrune counts what the prune of the filter matches before it runs: the conversations it takes, the ones it leaves because a
	// live process runs them, and the ones a pin keeps from it.
	CountPrune(ctx context.Context, f *sessionsv1.Filter) (*sessionsv1.PruneCounts, error)
	// Sweep removes the empty sessions left behind on the profile, or on every profile for an empty one, or lists them on a dry run:
	// terminal app sessions that ended with no title and no message, and open sessions with no title and no message that a schedule, a
	// board, a subagent run, a tool or a rescue left, each a day after it started and was last active. A sweep that another writer
	// keeps from the store after some writes stops there, and a later write that fails returns its error with what went before it.
	Sweep(ctx context.Context, request *sessionsv1.SweepRequest) (*sessionsv1.SweepResponse, error)
	// ListRevision returns the session list revision and the schema cookie of the file, read in one view whose wait for another
	// process's lock lasts at most wait. A list is current while both are unchanged: a restore can tie the revision and moves the cookie.
	// kept is false, with zero for both, when the file keeps no revision, and a list then compares ListDigest
	ListRevision(ctx context.Context, wait time.Duration) (revision, cookie int64, kept bool, err error)
	// ListDigest returns the listed columns the sessions table has and a 16-byte digest of them over every session ordered by id, which
	// moves with every change to a listed column and with no other change. Both are nil when the table has none of them
	ListDigest(ctx context.Context, wait time.Duration) (fields []string, digest []byte, err error)
	// CompactSettled compacts one bounded batch of the results that settled inputs of live sessions keep past the retry horizon, oldest
	// settlement first: the reply, the outcome flags and the usage stay, and the copies of the transcript go. It returns how many results
	// it compacted, and a pass with nothing due reads once and writes nothing.
	CompactSettled(ctx context.Context) (int, error)
	// ExportSafe counts the stored message rows of the session, of every kind, up to one past most, and refuses a session with more than
	// most with the refusal TooLarge makes, before an export reads any of them. A most of 0 counts nothing and reads nothing, and a
	// negative one is refused
	ExportSafe(ctx context.Context, id string, most int64) (int64, error)
}

// Reclaim is what a prune of old sessions would free, as Reclaimable measures it
type Reclaim struct {
	// Prunable counts the sessions the prune would delete, and Total every session of the store
	Prunable, Total int64
	// Bytes is the part of the store file the deleted messages take: the file size times their share of the stored message bytes
	Bytes int64
}

// Reclaimable measures what a prune of the sessions last active before cutoff, on every profile, would free in a store file of size bytes.
// It weighs the sessions by the stored bytes of their messages rather than by how many messages they hold, since old messages are far
// smaller than recent ones and the message count leaves out the inactive rows a prune deletes too.
func Reclaimable(ctx context.Context, store Store, cutoff time.Time, size int64) (Reclaim, error) {
	// The automatic prune takes archived sessions too, so they count here as well
	estimate, err := store.Estimate(ctx, &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestamppb.New(cutoff),
		IncludeArchived: true}, Estimate: true}, true)
	if err != nil {
		return Reclaim{}, err
	}
	out := Reclaim{Prunable: estimate.GetPrunable(), Total: estimate.GetTotal()}
	// The share never exceeds the whole file, also when messages were written between the two sums
	if total := max(estimate.GetTotalBytes(), estimate.GetPrunableBytes()); total > 0 && size > 0 {
		out.Bytes = int64(float64(size) * float64(estimate.GetPrunableBytes()) / float64(total))
	}
	return out, nil
}
