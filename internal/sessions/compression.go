package sessions

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Compression keeps the context compression state: its failures, the compacted transcript and the chain of continuation sessions. Only
// the process that runs a session compresses the session.
type Compression interface {
	// CompressionCooldown returns the failure that keeps compression off until a time, and how many fallbacks and ineffective passes
	// came in a row.
	CompressionCooldown(ctx context.Context, id string) (Cooldown, error)
	SetCompressionCooldown(ctx context.Context, id string, cooldown Cooldown) error
	// Compact folds away the active messages up to and including the message with id through, so they stay visible but are no longer
	// sent to the model, and stores the given messages after them in their place for the model. The first summary among the given
	// messages records the folded message uids as absorbed. Given messages at the start that carry a stored message id stay unchanged,
	// and messages stored after the summary was made follow it. Revision is the session transcript revision that TranscriptMark returned
	// before the summarized messages were read. A session edited in place since that read fails with ErrStale.
	Compact(ctx context.Context, id string, through, revision int64, messages []*sessionsv1.Message) error
	// Continue ends the session for compression and starts its continuation, a child session with the given messages. The continuation
	// takes the model, model settings, folder, surface and profile that child gives, and the parent's for each one child leaves empty. It
	// fails with ErrStale when the session was edited in place after revision or was already continued, and with
	// fault.ErrCompressionPublishRefused when the store does not have the session, the session ended at a boundary or messages is empty.
	Continue(ctx context.Context, id string, revision int64, child *sessionsv1.Session, messages []*sessionsv1.Message) (*sessionsv1.Session, error)
	// Tip returns the newest session continuation, or the session itself when it has no continuation.
	Tip(ctx context.Context, id string) (string, error)
	// Lineage lists the sessions in the compression chain that contains the session, oldest first.
	Lineage(ctx context.Context, id string) ([]string, error)
}

// Cooldown records consecutive compression failures and how long they keep compression off. Compressions counts how many times the
// session conversation was compressed so far. The store counts each stored compression, and SetCompressionCooldown never changes the
// count.
type Cooldown struct {
	Until            time.Time
	Error            string
	FallbackStreak   int
	IneffectiveCount int
	RecoveryDeadline time.Time
	OverloadStreak   int
	Compressions     int
}

// ErrStale refuses a compaction when its session changed in place after its messages were read. The caller then makes a new summary from
// the current messages. It has the kind fault.ErrHeldRowRewritten, so errors.Is also matches it against fault.ErrConflict.
var ErrStale = fault.ErrHeldRowRewritten.With("The session changed while it was being summarized.")
