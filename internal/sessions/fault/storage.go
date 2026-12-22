package fault

import (
	"errors"

	"connectrpc.com/connect/v2"
)

// ReasonBusy is the StoreError reason when a write times out waiting for lock contention.
const ReasonBusy = "busy"

var (
	// ErrTransient indicates a store failure that may succeed on retry (disk I/O, pool exhaustion, or lock contention).
	ErrTransient = &Kind{parent: ErrPersistence, cause: CauseDisk, code: connect.CodeUnavailable, text: "The session database could " +
		"not finish the write, so nothing was saved. Try again."}
	// ErrContention indicates lock contention from another writer; callers may wait and retry.
	ErrContention = &Kind{parent: ErrTransient, cause: CauseLocked, text: "The session database is busy with another writer, so " +
		"nothing was saved. Try again in a moment."}
	// ErrDiskFull indicates the filesystem has no remaining space for writes.
	ErrDiskFull = &Kind{parent: ErrTransient, cause: CauseDisk, code: connect.CodeResourceExhausted, text: "The disk containing the " +
		"session database is full, so icebath cannot save to it. Free some space, then try again."}
	// ErrPermanent indicates a non-transient store failure such as constraint violations, corruption, or schema errors.
	ErrPermanent = &Kind{parent: ErrPersistence, code: connect.CodeInternal, text: "The session database failed in a way that trying " +
		"again won't fix. Check it with /storage repair."}
	// ErrCorrupt indicates database damage.
	ErrCorrupt = &Kind{parent: ErrPermanent, cause: CauseCorrupt, code: connect.CodeDataLoss, text: "The session database is damaged, " +
		"so nothing was saved. Repair it with /storage repair."}
	// ErrQuarantined indicates structural database damage; the handle latches read-only and agents stash unsaved messages.
	ErrQuarantined = &Kind{parent: ErrCorrupt, text: "The session database is damaged beyond its search index, so icebath saves " +
		"nothing more to it. Repair it with /storage repair."}
	// ErrMalformedSchema indicates repairable schema catalog corruption; session rows remain intact.
	ErrMalformedSchema = &Kind{parent: ErrCorrupt, text: "The session database schema is damaged, but the sessions in it are intact. " +
		"Repair it with /storage repair."}
	// ErrIndexCorrupt indicates damage confined to the FTS search index; rebuilding the index recovers.
	ErrIndexCorrupt = &Kind{parent: ErrCorrupt, cause: CauseIndex, text: "The session search index is damaged, but the messages are " +
		"intact. Rebuild it with /storage repair."}
	// ErrDrift indicates missing schema tables or columns that a read-only open could not add (returned by admin operations).
	ErrDrift = &Kind{parent: ErrPermanent, text: "The session database is missing required tables or columns, and they could " +
		"not be added. Repair it with /storage repair."}
	// ErrUnavailable indicates the store cannot be reached or opened.
	ErrUnavailable = &Kind{parent: ErrPersistence, code: connect.CodeUnavailable, text: "icebath cannot reach or open the session " +
		"database. Check that its folder exists and is writable, then try again."}
	// ErrReplaced indicates the database file was replaced under an open handle; the handle is fenced and agents stash unsaved messages.
	ErrReplaced = &Kind{parent: ErrPersistence, cause: CauseReplaced, code: connect.CodeFailedPrecondition, text: "The session " +
		"database was replaced while icebath had it open, so icebath saves nothing more to it. Restart icebath to open the new file."}
	// ErrDeletedWAL indicates another live process is using a deleted WAL generation; writes stop to avoid splitting the log.
	ErrDeletedWAL = &Kind{parent: ErrReplaced, cause: CauseDeletedWAL, text: "Another icebath process still has an old write-ahead " +
		"log file open, so icebath stopped saving to keep the file safe. Nothing was lost. Quit all icebath processes, keep the " +
		"-wal file, and restart icebath."}
)

// StoreError wraps a driver error into a fault Kind while preserving the underlying driver error for errors.As.
type StoreError struct {
	// Kind classifies the failure; nil defaults to ErrPermanent.
	Kind *Kind
	// Text overrides the default error message for Kind when non-empty.
	Text string
	// Reason is ReasonBusy for lock-contention timeouts.
	Reason string
	// Err is the wrapped driver error.
	Err error
}

func (e *StoreError) Error() string {
	if e.Text != "" {
		return e.Text
	}
	return e.class().text
}

func (e *StoreError) Is(target error) bool { return e.class().Is(target) }
func (e *StoreError) Cause() Cause         { return e.class().Cause() }

// Unwrap returns the Connect error and, if present, the underlying driver error.
func (e *StoreError) Unwrap() []error {
	wire := e.class().wire(e.Error())
	if e.Err == nil {
		return []error{wire}
	}
	return []error{wire, e.Err}
}

func (e *StoreError) class() *Kind {
	if e.Kind == nil {
		return ErrPermanent
	}
	return e.Kind
}

// Contention constructs an ErrContention StoreError with ReasonBusy.
func Contention(text string, err error) *StoreError {
	return &StoreError{Kind: ErrContention, Text: text, Reason: ReasonBusy, Err: err}
}

// Drift indicates the store schema lags behind the declared schema (returned by physical admin operations).
type Drift struct {
	// Text overrides ErrDrift's default message when non-empty.
	Text string
	// Owned reports whether a live process owns the store so restarting it will apply migrations.
	Owned bool
	// Err is the underlying check error, if any.
	Err error
}

func (e *Drift) Error() string {
	if e.Text != "" {
		return e.Text
	}
	return ErrDrift.text
}

func (e *Drift) Is(target error) bool { return ErrDrift.Is(target) }
func (e *Drift) Cause() Cause         { return ErrDrift.Cause() }

// Unwrap returns the Connect error and, if present, the underlying check error.
func (e *Drift) Unwrap() []error {
	wire := ErrDrift.wire(e.Error())
	if e.Err == nil {
		return []error{wire}
	}
	return []error{wire, e.Err}
}

// StoreFailure reports whether err is a retriable storage error (Transient, Permanent, Unavailable, or Replaced)
// and not a Refusal verdict.
func StoreFailure(err error) bool {
	if errors.Is(err, ErrRefusal) {
		return false
	}
	return errors.Is(err, ErrTransient) || errors.Is(err, ErrPermanent) || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrReplaced)
}
