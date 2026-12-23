// Package fault defines the unified error taxonomy for session persistence.
// Stores translate driver errors into this hierarchy so callers can match errors with errors.Is/As
// and handlers map them directly to Connect status codes, user messages, and wire details.
package fault

import (
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Cause identifies the store error classification bucket as a string constant.
type Cause string

const (
	// CauseLocked indicates lock contention from another writer; retrying may succeed.
	CauseLocked Cause = "locked"
	// CauseCompression indicates a live compaction lease blocked the write.
	CauseCompression Cause = "compression"
	// CauseCompressionClosed indicates the session was closed by compaction; writes must target its continuation.
	CauseCompressionClosed Cause = "compression_closed"
	// CauseTurnLease indicates another process owns the session's active turn lease.
	CauseTurnLease Cause = "turn_lease"
	// CauseCorrupt indicates database file corruption requiring repair.
	CauseCorrupt Cause = "corrupt"
	// CauseIndex indicates damage confined to the SQLite FTS search index while message rows remain intact.
	CauseIndex Cause = "fts_index"
	// CauseReplaced indicates the database file at the open path was replaced externally.
	CauseReplaced Cause = "replaced"
	// CauseDeletedWAL indicates a live process is using a deleted write-ahead log generation.
	CauseDeletedWAL Cause = "deleted_wal"
	// CauseDisk indicates a full, read-only, or failing disk.
	CauseDisk Cause = "disk"
	// CauseRowMissing indicates the session row was deleted concurrently, requiring recreation and replay.
	CauseRowMissing Cause = "session_row_missing"
	// CauseUnknown indicates no bucket was declared; the store classifies the underlying driver error.
	CauseUnknown Cause = "unknown"
)

// Causes returns all classification buckets in canonical order.
func Causes() []Cause {
	return []Cause{CauseLocked, CauseCompression, CauseCompressionClosed, CauseTurnLease, CauseCorrupt, CauseIndex, CauseReplaced,
		CauseDeletedWAL, CauseDisk, CauseRowMissing, CauseUnknown}
}

// Kind represents a node in the fault error hierarchy.
// errors.Is matches a Kind against itself and all of its ancestors.
type Kind struct {
	parent *Kind
	// Empty cause inherits from parent.
	cause Cause
	// Zero code inherits from parent.
	code connect.Code
	text string
}

// Error returns the default message for the kind.
func (k *Kind) Error() string { return k.text }

// Is reports whether target is k or an ancestor of k.
func (k *Kind) Is(target error) bool {
	for at := k; at != nil; at = at.parent {
		if target == error(at) {
			return true
		}
	}
	return false
}

// Cause returns the classification bucket for k, inheriting from the nearest ancestor if unset.
func (k *Kind) Cause() Cause {
	for at := k; at != nil; at = at.parent {
		if at.cause != "" {
			return at.cause
		}
	}
	return CauseUnknown
}

// Unwrap returns the Connect error produced when k is returned directly from a handler.
func (k *Kind) Unwrap() error { return k.wire(k.text) }

// With returns an error matching k (and its ancestors) with a custom error message.
func (k *Kind) With(text string) error { return &classed{kind: k, text: text} }

// answer returns the Connect status code for k, inheriting from the nearest ancestor if zero.
func (k *Kind) answer() connect.Code {
	for at := k; at != nil; at = at.parent {
		if at.code != 0 {
			return at.code
		}
	}
	return connect.CodeInternal
}

// wire builds a Connect error with k's status code and message.
func (k *Kind) wire(message string) *connect.Error {
	return connect.NewError(k.answer(), message)
}

// classed pairs a Kind with a custom error message.
type classed struct {
	kind *Kind
	text string
}

func (e *classed) Error() string        { return e.text }
func (e *classed) Is(target error) bool { return e.kind.Is(target) }
func (e *classed) Cause() Cause         { return e.kind.Cause() }
func (e *classed) Unwrap() error        { return e.kind.wire(e.text) }

var (
	// ErrPersistence is the root error kind for all session persistence errors.
	ErrPersistence = &Kind{cause: CauseUnknown, code: connect.CodeInternal, text: "The session store failed, so nothing was saved. " +
		"Try again."}
	// ErrNotFound indicates a required record was not found in the caller's scope.
	ErrNotFound = &Kind{parent: ErrPersistence, code: connect.CodeNotFound, text: "The session store has no matching record, so nothing " +
		"was changed."}
	// ErrRowMissing indicates a session row was deleted during a write.
	ErrRowMissing = &Kind{parent: ErrNotFound, cause: CauseRowMissing, text: "The session was deleted while a write to it ran, so " +
		"the write was not saved."}
	// ErrExportTooLarge indicates a bounded JSON export exceeded MaxExportMessages.
	ErrExportTooLarge = &Kind{parent: ErrPersistence, code: connect.CodeFailedPrecondition, text: "The session exceeds " +
		"the JSON export message limit. Export it as Markdown with /storage export, or raise sessions.max_export_messages in /settings."}
	// ErrUnsupported indicates the active storage engine does not support the requested capability.
	ErrUnsupported = &Kind{parent: ErrPersistence, code: connect.CodeUnimplemented, text: "The active session storage does not " +
		"support that, so the request did not run."}
)

// NotFound indicates a required record does not exist in the caller's scope.
type NotFound struct {
	// Entity is the record type (e.g. "session", "admission") and ID is its identifier.
	Entity, ID string
	// Text overrides the default error message when non-empty.
	Text string
	kind *Kind
}

func (e *NotFound) Error() string {
	switch {
	case e.Text != "":
		return e.Text
	case e.ID == "":
		return "No matching " + words(e.Entity) + " was found, so nothing was changed."
	}
	return "No " + words(e.Entity) + " " + e.ID + " was found, so nothing was changed."
}

// Is matches ancestor kinds or another NotFound with the same entity and either an empty or matching ID.
func (e *NotFound) Is(target error) bool {
	if other, ok := target.(*NotFound); ok {
		return other.Entity == e.Entity && (other.ID == "" || other.ID == e.ID)
	}
	return e.class().Is(target)
}

func (e *NotFound) Cause() Cause  { return e.class().Cause() }
func (e *NotFound) Unwrap() error { return e.class().wire(e.Error()) }

func (e *NotFound) class() *Kind {
	if e.kind == nil {
		return ErrNotFound
	}
	return e.kind
}

// RowMissing indicates a session row was deleted concurrently while a write ran.
// errors.As matches the underlying NotFound in its chain.
type RowMissing struct {
	Session string
}

func (e *RowMissing) Error() string {
	return strs.Capital(named("session", e.Session)) + " was deleted while a write to it ran, so the write was not saved."
}

func (e *RowMissing) Unwrap() error {
	return &NotFound{Entity: "session", ID: e.Session, Text: e.Error(), kind: ErrRowMissing}
}

// ExportTooLarge indicates a bounded export exceeded the configured message limit.
type ExportTooLarge struct {
	Session string
	// Count is the exportable message count; Limit is the configured cap.
	Count, Limit int64
}

func (e *ExportTooLarge) Error() string {
	return fmt.Sprintf("Session %s has more than %s messages (the JSON export limit). Export it as Markdown with /storage export, "+
		"or raise sessions.max_export_messages in /settings.", e.Session, strs.Number(float64(e.Limit)))
}

func (e *ExportTooLarge) Is(target error) bool { return ErrExportTooLarge.Is(target) }
func (e *ExportTooLarge) Cause() Cause         { return ErrExportTooLarge.Cause() }
func (e *ExportTooLarge) Unwrap() error        { return ErrExportTooLarge.wire(e.Error()) }

// Unsupported indicates the active storage engine does not support a required capability.
type Unsupported struct {
	Capability string
}

func (e *Unsupported) Error() string {
	return "The active session storage does not support " + words(e.Capability) + ", so the request did not run."
}

func (e *Unsupported) Is(target error) bool { return ErrUnsupported.Is(target) }
func (e *Unsupported) Cause() Cause         { return ErrUnsupported.Cause() }
func (e *Unsupported) Unwrap() error        { return ErrUnsupported.wire(e.Error()) }

// CauseOf returns the first non-unknown Cause declared in err's unwrap chain, or CauseUnknown.
func CauseOf(err error) Cause {
	found := CauseUnknown
	walk(err, func(at error) bool {
		caused, ok := at.(interface{ Cause() Cause })
		if !ok {
			return false
		}
		if cause := caused.Cause(); cause != "" && cause != CauseUnknown {
			found = cause
			return true
		}
		return false
	})
	return found
}

// walk traverses err's unwrap tree depth-first until visit returns true.
func walk(err error, visit func(error) bool) bool {
	for err != nil {
		if visit(err) {
			return true
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				if walk(inner, visit) {
					return true
				}
			}
			return false
		default:
			return false
		}
	}
	return false
}

// words converts an underscore-delimited entity name to space-separated text, defaulting to "record".
func words(entity string) string {
	entity = strings.TrimSpace(strings.ReplaceAll(entity, "_", " "))
	if entity == "" {
		return "record"
	}
	return entity
}

// named formats entity and id as "<entity> <id>", or "the <entity>" when id is empty.
func named(entity, id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return "the " + words(entity)
	}
	return words(entity) + " " + id
}
