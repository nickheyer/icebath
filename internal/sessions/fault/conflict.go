package fault

import (
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var (
	// ErrConflict indicates a write collided with concurrent state without a typed loser result.
	ErrConflict = &Kind{parent: ErrPersistence, code: connect.CodeAborted, text: "Another writer changed the same records first, so " +
		"nothing was written. Try again."}
	// ErrCompressionClosed indicates a write targeted a session already closed by compaction; writes belong in the continuation.
	ErrCompressionClosed = &Kind{parent: ErrConflict, cause: CauseCompressionClosed, code: connect.CodeFailedPrecondition,
		text: "The session ended when its context was summarized, so nothing was written to it. Continue in the following session."}
	// ErrCompressionBusy indicates a compaction lost its lease before committing.
	ErrCompressionBusy = &Kind{parent: ErrConflict, cause: CauseCompression, text: "The summary lost its lease before it was saved, " +
		"so nothing was written."}
	// ErrCompressionInProgress indicates another process has an active compaction lease on the session.
	ErrCompressionInProgress = &Kind{parent: ErrCompressionBusy, text: "Another process is summarizing the session, so nothing was " +
		"written. Try again once it finishes."}
	// ErrTurnLeaseLost indicates a write presented a lost turn lease or conflicted with another process's active turn lease.
	ErrTurnLeaseLost = &Kind{parent: ErrConflict, cause: CauseTurnLease, text: "Another process took over the session, so this write " +
		"was refused. Wait for it to finish, then send the message again."}
	// ErrWriteGuarded indicates a guarded delete was blocked by an active turn or compaction lease in the session or its subagents.
	ErrWriteGuarded = &Kind{parent: ErrConflict, code: connect.CodeFailedPrecondition, text: "A turn or summary is running in this " +
		"session or a subagent session, so nothing was deleted. Try again once it finishes."}
	// ErrRewindRefused indicates a turn rewind failed a transcript precondition (see RewindRefused for details).
	ErrRewindRefused = &Kind{parent: ErrConflict, text: "The rewind was refused, so nothing was rewound. Try again."}
	// ErrHeldRowRewritten indicates another writer modified a held message row before compaction committed.
	ErrHeldRowRewritten = &Kind{parent: ErrConflict, text: "Another writer modified a message in the session before the summary was " +
		"saved, so the newer version was kept."}
	// ErrPruneRowUnresolved indicates an in-place prune could not locate the target live row; callers fall back to full compaction.
	ErrPruneRowUnresolved = &Kind{parent: ErrConflict, text: "icebath could not find the stored row for a pruned message, so nothing " +
		"was rewritten in place."}
	// ErrPruneRowStale indicates another writer modified a live row during in-place pruning; callers skip the pass.
	ErrPruneRowStale = &Kind{parent: ErrPruneRowUnresolved, text: "A message in the session changed before it was pruned, so this " +
		"pass was skipped."}
	// ErrCooldownRestoreRefused indicates stored compaction cooldown changed from the snapshot before restoration.
	ErrCooldownRestoreRefused = &Kind{parent: ErrConflict, text: "The summary cooldown changed after it was saved, so the saved " +
		"cooldown was not restored."}
	// ErrCompressionPublishRefused indicates compaction commit failed a parent or child session precondition other than the lease.
	ErrCompressionPublishRefused = &Kind{parent: ErrConflict, text: "The summary could not be saved because its parent or child " +
		"session changed. Nothing was written."}
	// ErrLedgered indicates moving a session to another profile was blocked because it has admission or worker history.
	ErrLedgered = &Kind{parent: ErrConflict, code: connect.CodeFailedPrecondition, text: "The move to another profile was refused " +
		"because the session has admission or worker history."}
)

// Conflict represents a write collision with concurrent state.
type Conflict struct {
	// Entity is the record type (e.g. "session") and ID is its identifier.
	Entity, ID string
	// Text overrides the default error message when non-empty.
	Text string
	kind *Kind
}

func (c *Conflict) Error() string {
	if c.Text != "" {
		return c.Text
	}
	return conflictText(c.class(), named(c.Entity, c.ID))
}

func (c *Conflict) Is(target error) bool { return c.class().Is(target) }
func (c *Conflict) Cause() Cause         { return c.class().Cause() }
func (c *Conflict) Unwrap() error        { return c.class().wire(c.Error()) }

func (c *Conflict) class() *Kind {
	if c.kind == nil {
		return ErrConflict
	}
	return c.kind
}

// conflictText formats the default error message for kind and record.
func conflictText(kind *Kind, record string) string {
	switch kind {
	case ErrCompressionBusy:
		return "The summary lease on " + record + " was lost before the summary was saved, so nothing was written."
	case ErrCompressionInProgress:
		return "Another process is summarizing " + record + ", so nothing was written. Try again once it finishes."
	case ErrTurnLeaseLost:
		return "Another process took over " + record + ", so this write was refused. Wait for it to finish, then send the message again."
	case ErrWriteGuarded:
		return "A turn or summary is running in " + record + " or a subagent session, so nothing was deleted. Try again " +
			"once it finishes."
	case ErrHeldRowRewritten:
		return "Another writer modified a message in " + record + " before the summary was saved, so the newer version was kept."
	case ErrPruneRowUnresolved:
		return "icebath could not find the stored row for a pruned message in " + record + ", so nothing was rewritten in place."
	case ErrPruneRowStale:
		return "A message in " + record + " changed before it was pruned, so this pass was skipped."
	case ErrCooldownRestoreRefused:
		return "The summary cooldown in " + record + " changed after it was saved, so the saved cooldown was not restored."
	case ErrCompressionPublishRefused:
		return "The summary for " + record + " could not be saved because its parent or child session changed. Nothing was written."
	case ErrLedgered:
		return "The move to another profile was refused because " + record + " has admission or worker history."
	}
	return "Another writer changed " + record + " first, so nothing was written. Try again."
}

// onSession constructs a session Conflict of the given kind.
func onSession(kind *Kind, session, text string) *Conflict {
	return &Conflict{Entity: "session", ID: session, Text: text, kind: kind}
}

// CompressionBusy returns ErrCompressionBusy for session.
func CompressionBusy(session, text string) *Conflict {
	return onSession(ErrCompressionBusy, session, text)
}

// CompressionInProgress returns ErrCompressionInProgress for session.
func CompressionInProgress(session string) *Conflict {
	return onSession(ErrCompressionInProgress, session, "")
}

// TurnLeaseLost returns ErrTurnLeaseLost for session.
func TurnLeaseLost(session, text string) *Conflict { return onSession(ErrTurnLeaseLost, session, text) }

// WriteGuarded returns ErrWriteGuarded for session.
func WriteGuarded(session string) *Conflict { return onSession(ErrWriteGuarded, session, "") }

// HeldRowRewritten returns ErrHeldRowRewritten for session.
func HeldRowRewritten(session string) *Conflict { return onSession(ErrHeldRowRewritten, session, "") }

// PruneRowUnresolved returns ErrPruneRowUnresolved for session.
func PruneRowUnresolved(session string) *Conflict {
	return onSession(ErrPruneRowUnresolved, session, "")
}

// PruneRowStale returns ErrPruneRowStale for session.
func PruneRowStale(session string) *Conflict { return onSession(ErrPruneRowStale, session, "") }

// CooldownRestoreRefused returns ErrCooldownRestoreRefused for session.
func CooldownRestoreRefused(session, text string) *Conflict {
	return onSession(ErrCooldownRestoreRefused, session, text)
}

// CompressionPublishRefused returns ErrCompressionPublishRefused for session.
func CompressionPublishRefused(session, text string) *Conflict {
	return onSession(ErrCompressionPublishRefused, session, text)
}

// Ledgered returns ErrLedgered for session.
func Ledgered(session string) *Conflict { return onSession(ErrLedgered, session, "") }

// CompressionClosed indicates a write targeted a session already closed by compaction.
// errors.As matches the underlying Conflict in its chain.
type CompressionClosed struct {
	Session string
	// Tip is the active continuation session ID resolved in the same read (or Session if none exists).
	Tip string
}

func (e *CompressionClosed) Error() string {
	ended := strs.Capital(named("session", e.Session)) + " ended when its context was summarized, so nothing was written to it."
	if e.Tip == "" || e.Tip == e.Session {
		return ended
	}
	return ended + " Continue in session " + e.Tip + "."
}

func (e *CompressionClosed) Unwrap() error {
	return &Conflict{Entity: "session", ID: e.Session, Text: e.Error(), kind: ErrCompressionClosed}
}

// RewindReason identifies the precondition that rejected a rewind.
type RewindReason string

const (
	// RewindHistoryChanged indicates session history changed before the rewind committed.
	RewindHistoryChanged RewindReason = "history_changed"
	// RewindTargetUnidentified indicates the rewind target is missing a durable row identity.
	RewindTargetUnidentified RewindReason = "target_unidentified"
	// RewindTargetChanged indicates the rewind target changed before the rewind committed.
	RewindTargetChanged RewindReason = "target_changed"
	// RewindHandoffLost indicates the rewind committed but post-commit verification found the summary handoff missing.
	RewindHandoffLost RewindReason = "handoff_lost"
)

// RewindRefused indicates a user turn rewind failed a transcript precondition.
// errors.As matches the underlying Conflict in its chain.
type RewindRefused struct {
	Session string
	Reason  RewindReason
	// Text overrides the default error message for Reason when non-empty.
	Text string
}

func (e *RewindRefused) Error() string {
	if e.Text != "" {
		return e.Text
	}
	switch e.Reason {
	case RewindHistoryChanged:
		return "The session changed before the rewind could be saved, so nothing was rewound. Try again."
	case RewindTargetUnidentified:
		return "The rewind target has no stored identity, so nothing was rewound."
	case RewindTargetChanged:
		return "The rewind target changed before the rewind could be saved, so nothing was rewound. Try again."
	case RewindHandoffLost:
		return "The rewind was saved, but the required summary handoff is missing."
	}
	return ErrRewindRefused.text
}

func (e *RewindRefused) Unwrap() error {
	return &Conflict{Entity: "transcript", ID: e.Session, Text: e.Error(), kind: ErrRewindRefused}
}

// GuardRefusal reports whether err is a turn-lease or compaction-lease guard refusal.
func GuardRefusal(err error) bool {
	return errors.Is(err, ErrTurnLeaseLost) || errors.Is(err, ErrCompressionInProgress)
}

// Busy builds a session_busy Refusal for a guard refusal, setting Field to "compression" for active compaction leases.
func Busy(err error) *Refusal {
	if errors.Is(err, ErrCompressionInProgress) {
		return &Refusal{Reason: ReasonSessionBusy, Field: "compression"}
	}
	return &Refusal{Reason: ReasonSessionBusy}
}
