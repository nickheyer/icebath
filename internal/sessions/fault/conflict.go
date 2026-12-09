package fault

import (
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

var (
	// ErrConflict is a write that collided with concurrent state in a way the operation's contract does not answer with a typed loser
	// result
	ErrConflict = &Kind{parent: ErrPersistence, code: connect.CodeAborted, text: "Another writer changed the same records first, so " +
		"nothing was written. Try again."}
	// ErrCompressionClosed is a transcript write to a session that a summary already ended. Nothing was written, and the write belongs
	// in the continuation
	ErrCompressionClosed = &Kind{parent: ErrConflict, cause: CauseCompressionClosed, code: connect.CodeFailedPrecondition,
		text: "The session ended when its context was summarized, so nothing was written to it. Continue in the session that follows it."}
	// ErrCompressionBusy is a summary that owns the session while the caller does not hold its lease. A summarizer that lost its own
	// lease fails at once, and nothing was written
	ErrCompressionBusy = &Kind{parent: ErrConflict, cause: CauseCompression, text: "The summary lost its lease before it was saved, " +
		"so nothing was written."}
	// ErrCompressionInProgress is a write that met another process's live summary lease. The summary is saved within seconds, so the
	// write may succeed later. A kind of ErrCompressionBusy
	ErrCompressionInProgress = &Kind{parent: ErrCompressionBusy, text: "Another process is summarizing the session, so nothing was " +
		"written. Try again once it finishes."}
	// ErrTurnLeaseLost is a transcript write that presented a lost turn lease, or a rewrite that another process's live turn lease
	// refused. Nothing was written
	ErrTurnLeaseLost = &Kind{parent: ErrConflict, cause: CauseTurnLease, text: "Another process took over the session, so this write " +
		"was refused. Wait for it to finish, then send the message again."}
	// ErrWriteGuarded is a guarded delete refused because the session or a subagent session in its cascade has a live turn lease or
	// summary lease. The error identifies the requested session and never the member that refused. Nothing was removed
	ErrWriteGuarded = &Kind{parent: ErrConflict, code: connect.CodeFailedPrecondition, text: "A turn or a summary is running in the " +
		"session or in a subagent session under it, so nothing was deleted. Try again once it finishes."}
	// ErrRewindRefused is a user turn rewind that a transcript precondition refused. RewindRefused carries the reason
	ErrRewindRefused = &Kind{parent: ErrConflict, text: "The rewind was refused, so nothing was rewound. Try again."}
	// ErrHeldRowRewritten is a summary commit that found a held row rewritten in place by another writer. Nothing was written, and
	// the newer version stays
	ErrHeldRowRewritten = &Kind{parent: ErrConflict, text: "Another writer rewrote a message in the session before the summary was " +
		"saved, so the newer version stays."}
	// ErrPruneRowUnresolved is an in-place prune rewrite that could not find the exact live row for a changed message. Nothing was
	// written, and the caller commits through the full summary instead
	ErrPruneRowUnresolved = &Kind{parent: ErrConflict, text: "icebath could not find the stored row for a pruned message, so nothing " +
		"was rewritten in place."}
	// ErrPruneRowStale is a live row that no longer has the message body being pruned, because another writer rewrote it. The caller
	// skips the pass and never falls back to the full summary. A kind of ErrPruneRowUnresolved
	ErrPruneRowStale = &Kind{parent: ErrPruneRowUnresolved, text: "A message in the session changed before it was pruned, so this " +
		"pass was skipped."}
	// ErrCooldownRestoreRefused is a summary cooldown restore refused because the stored cooldown differs from the snapshot. Nothing
	// was written
	ErrCooldownRestoreRefused = &Kind{parent: ErrConflict, text: "The summary cooldown changed after it was saved, so the saved " +
		"cooldown was not restored."}
	// ErrCompressionPublishRefused is a summary publish refused on a parent or child session precondition other than the lease.
	// Nothing was written
	ErrCompressionPublishRefused = &Kind{parent: ErrConflict, text: "The summary could not be saved, because its parent or child " +
		"session changed. Nothing was written."}
	// ErrLedgered is a session with admission or worker history that a move to another profile refused
	ErrLedgered = &Kind{parent: ErrConflict, code: connect.CodeFailedPrecondition, text: "The move to another profile was refused, " +
		"because the session has admission or worker history."}
)

// Conflict is a write that collided with concurrent state. The constructors below make each conflict class on a session, and a
// Conflict literal is the plain ErrConflict on any entity.
type Conflict struct {
	// Entity is the record type the write collided on, such as session, and ID is the record id
	Entity, ID string
	// Text replaces the usual sentence when it is set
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

// conflictText returns the usual sentence for a conflict with the kind on the record that the phrase identifies
func conflictText(kind *Kind, record string) string {
	switch kind {
	case ErrCompressionBusy:
		return "The summary lease on " + record + " was lost before the summary was saved, so nothing was written."
	case ErrCompressionInProgress:
		return "Another process is summarizing " + record + ", so nothing was written. Try again once it finishes."
	case ErrTurnLeaseLost:
		return "Another process took over " + record + ", so this write was refused. Wait for it to finish, then send the message again."
	case ErrWriteGuarded:
		return "A turn or a summary is running in " + record + " or in a subagent session under it, so nothing was deleted. Try again " +
			"once it finishes."
	case ErrHeldRowRewritten:
		return "Another writer rewrote a message in " + record + " before the summary was saved, so the newer version stays."
	case ErrPruneRowUnresolved:
		return "icebath could not find the stored row for a pruned message in " + record + ", so nothing was rewritten in place."
	case ErrPruneRowStale:
		return "A message in " + record + " changed before it was pruned, so this pass was skipped."
	case ErrCooldownRestoreRefused:
		return "The summary cooldown in " + record + " changed after it was saved, so the saved cooldown was not restored."
	case ErrCompressionPublishRefused:
		return "The summary for " + record + " could not be saved, because its parent or child session changed. Nothing was written."
	case ErrLedgered:
		return "The move to another profile was refused, because " + record + " has admission or worker history."
	}
	return "Another writer changed " + record + " first, so nothing was written. Try again."
}

// onSession returns a session conflict with the kind, and with text in place of the usual sentence when text is set
func onSession(kind *Kind, session, text string) *Conflict {
	return &Conflict{Entity: "session", ID: session, Text: text, kind: kind}
}

// CompressionBusy returns ErrCompressionBusy on the session, for a summarizer that lost its own lease.
func CompressionBusy(session, text string) *Conflict {
	return onSession(ErrCompressionBusy, session, text)
}

// CompressionInProgress returns ErrCompressionInProgress on the session, for a write that met another process's live summary lease.
func CompressionInProgress(session string) *Conflict {
	return onSession(ErrCompressionInProgress, session, "")
}

// TurnLeaseLost returns ErrTurnLeaseLost on the session, for a transcript write with a lost turn lease or a lease another process has.
func TurnLeaseLost(session, text string) *Conflict { return onSession(ErrTurnLeaseLost, session, text) }

// WriteGuarded returns ErrWriteGuarded on the requested session, for a guarded delete with a live lease in its cascade.
func WriteGuarded(session string) *Conflict { return onSession(ErrWriteGuarded, session, "") }

// HeldRowRewritten returns ErrHeldRowRewritten on the session, for a summary commit that found a held row rewritten in place.
func HeldRowRewritten(session string) *Conflict { return onSession(ErrHeldRowRewritten, session, "") }

// PruneRowUnresolved returns ErrPruneRowUnresolved on the session, for an in-place prune that could not find the live row.
func PruneRowUnresolved(session string) *Conflict {
	return onSession(ErrPruneRowUnresolved, session, "")
}

// PruneRowStale returns ErrPruneRowStale on the session, for an in-place prune that found the row rewritten by another writer.
func PruneRowStale(session string) *Conflict { return onSession(ErrPruneRowStale, session, "") }

// CooldownRestoreRefused returns ErrCooldownRestoreRefused on the session, for a refused summary cooldown restore.
func CooldownRestoreRefused(session, text string) *Conflict {
	return onSession(ErrCooldownRestoreRefused, session, text)
}

// CompressionPublishRefused returns ErrCompressionPublishRefused on the session, for a summary publish refused on a precondition other
// than the lease.
func CompressionPublishRefused(session, text string) *Conflict {
	return onSession(ErrCompressionPublishRefused, session, text)
}

// Ledgered returns ErrLedgered on the session, for a profile move refused because the session has admission or worker history.
func Ledgered(session string) *Conflict { return onSession(ErrLedgered, session, "") }

// CompressionClosed is a transcript write to a session that a summary already ended. Nothing was written. errors.As also finds the
// Conflict on the session in its chain.
type CompressionClosed struct {
	Session string
	// Tip is the live continuation that the store resolved in the same read: the newest continuation for the closed session, or the
	// session itself when it has no continuation. The caller adopts the tip and retries once, and checks for itself that the tip still
	// accepts writes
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

// RewindReason is the transcript precondition that refused a rewind.
type RewindReason string

const (
	// RewindHistoryChanged means the session history changed before the rewind was saved. Nothing was written
	RewindHistoryChanged RewindReason = "history_changed"
	// RewindTargetUnidentified means the rewind target has no durable row identity. Nothing was written
	RewindTargetUnidentified RewindReason = "target_unidentified"
	// RewindTargetChanged means the rewind target changed before the rewind was saved. Nothing was written
	RewindTargetChanged RewindReason = "target_changed"
	// RewindHandoffLost means the rewind committed, and the check after it found the summary handoff gone
	RewindHandoffLost RewindReason = "handoff_lost"
)

// RewindRefused is a user turn rewind that a transcript precondition refused. Callers show the sentence unchanged. errors.As also finds
// the Conflict on the transcript in its chain.
type RewindRefused struct {
	Session string
	Reason  RewindReason
	// Text replaces the usual sentence for the reason when it is set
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
		return "The rewind was saved, but the summary handoff it had to keep is gone."
	}
	return ErrRewindRefused.text
}

func (e *RewindRefused) Unwrap() error {
	return &Conflict{Entity: "transcript", ID: e.Session, Text: e.Error(), kind: ErrRewindRefused}
}

// GuardRefusal reports whether err is a transcript guard refusal: a live turn lease or another process's live summary lease that
// protects the target. Busy turns such an error into the refusal a client reads.
func GuardRefusal(err error) bool {
	return errors.Is(err, ErrTurnLeaseLost) || errors.Is(err, ErrCompressionInProgress)
}

// Busy returns the session_busy refusal a client reads for a guard refusal. A held summary lease sets Field to compression, because
// stopping the turn does not end the summary.
func Busy(err error) *Refusal {
	if errors.Is(err, ErrCompressionInProgress) {
		return &Refusal{Reason: ReasonSessionBusy, Field: "compression"}
	}
	return &Refusal{Reason: ReasonSessionBusy}
}
