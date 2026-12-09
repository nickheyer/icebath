// Package fault is the one error family of session persistence and ports the upstream core error taxonomy. Stores translate every
// driver error into it, contracts refuse with it, and callers tell its errors apart with errors.Is and errors.As. Each error carries a
// cause bucket for the store's classification and the service error a handler answers with, so a refusal reaches a client with its code,
// its sentence and its wire reason without a mapping table in every server.
package fault

import (
	"fmt"
	"strings"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Cause is the bucket the store's error classification answers for an error. Clients compare the values as strings.
type Cause string

const (
	// CauseLocked means another writer holds the store or a lock on it, so a wait and a retry may succeed
	CauseLocked Cause = "locked"
	// CauseCompression means a live summary lease refused the write
	CauseCompression Cause = "compression"
	// CauseCompressionClosed means the session ended in a summary, and its continuation takes the write
	CauseCompressionClosed Cause = "compression_closed"
	// CauseTurnLease means another party holds the session turn, which is a fence and not a storage failure
	CauseTurnLease Cause = "turn_lease"
	// CauseCorrupt means the database file is damaged, so the remedy is a repair and not free space
	CauseCorrupt Cause = "corrupt"
	// CauseIndex means SQLite confined the damage to the search index, and the stored messages are intact
	CauseIndex Cause = "fts_index"
	// CauseReplaced means another file replaced the database at its path while the process had it open
	CauseReplaced Cause = "replaced"
	// CauseDeletedWAL means a live process holds a deleted write-ahead log generation
	CauseDeletedWAL Cause = "deleted_wal"
	// CauseDisk means the disk is full, read-only or failing
	CauseDisk Cause = "disk"
	// CauseRowMissing means the session row was deleted under a live writer, which makes the row again and replays the write
	CauseRowMissing Cause = "session_row_missing"
	// CauseUnknown means the error has no bucket, so the store classifies the driver error instead
	CauseUnknown Cause = "unknown"
)

// Causes returns every classification bucket in upstream order, for consumers that enumerate them.
func Causes() []Cause {
	return []Cause{CauseLocked, CauseCompression, CauseCompressionClosed, CauseTurnLease, CauseCorrupt, CauseIndex, CauseReplaced,
		CauseDeletedWAL, CauseDisk, CauseRowMissing, CauseUnknown}
}

// Kind is one class in the family. errors.Is matches an error against its own kind and every kind above it, the way an except clause
// for a base class catches its subclasses. A kind is also an error itself, with the usual sentence for the class.
type Kind struct {
	parent *Kind
	// An empty cause inherits the parent cause
	cause Cause
	// A zero code inherits the parent code
	code connect.Code
	text string
}

// Error returns the usual sentence for the kind.
func (k *Kind) Error() string { return k.text }

// Is reports whether target is the kind itself or a kind above it.
func (k *Kind) Is(target error) bool {
	for at := k; at != nil; at = at.parent {
		if target == error(at) {
			return true
		}
	}
	return false
}

// Cause returns the classification bucket for the kind. A kind without a cause inherits the cause from the nearest kind above it.
func (k *Kind) Cause() Cause {
	for at := k; at != nil; at = at.parent {
		if at.cause != "" {
			return at.cause
		}
	}
	return CauseUnknown
}

// Unwrap returns the service error a handler answers with when it returns the kind itself.
func (k *Kind) Unwrap() error { return k.wire(k.text) }

// With returns an error that has the kind and says text in place of the usual sentence. A package defines its own sentinel this way,
// and errors.Is still matches the sentinel against the kind and every kind above it.
func (k *Kind) With(text string) error { return &classed{kind: k, text: text} }

// answer returns the service code for the kind. A kind without a code inherits the code from the nearest kind above it
func (k *Kind) answer() connect.Code {
	for at := k; at != nil; at = at.parent {
		if at.code != 0 {
			return at.code
		}
	}
	return connect.CodeInternal
}

// wire returns the service error with the code for the kind and the message
func (k *Kind) wire(message string) *connect.Error {
	return connect.NewError(k.answer(), message)
}

// classed is an error that Kind.With makes: a kind with a custom sentence
type classed struct {
	kind *Kind
	text string
}

func (e *classed) Error() string        { return e.text }
func (e *classed) Is(target error) bool { return e.kind.Is(target) }
func (e *classed) Cause() Cause         { return e.kind.Cause() }
func (e *classed) Unwrap() error        { return e.kind.wire(e.text) }

var (
	// ErrPersistence is the family root: errors.Is matches every family error against it. No store returns it alone
	ErrPersistence = &Kind{cause: CauseUnknown, code: connect.CodeInternal, text: "The session store failed, so nothing was saved. " +
		"Try again."}
	// ErrNotFound is an operation that needs an existing record and found none in the caller's scope
	ErrNotFound = &Kind{parent: ErrPersistence, code: connect.CodeNotFound, text: "The session store has no such record, so nothing " +
		"was changed."}
	// ErrRowMissing is a transcript write that found its session row deleted under it. A kind of ErrNotFound
	ErrRowMissing = &Kind{parent: ErrNotFound, cause: CauseRowMissing, text: "The session was deleted while a write to it ran, so " +
		"the write was not saved."}
	// ErrExportTooLarge is a bounded export that refused to run because the session has more messages than the limit
	ErrExportTooLarge = &Kind{parent: ErrPersistence, code: connect.CodeFailedPrecondition, text: "The session has more messages " +
		"than the JSON export limit. Export it as Markdown with Export in /storage, or raise Export limit there."}
	// ErrUnsupported is an operation that needs a capability the session storage in use does not declare
	ErrUnsupported = &Kind{parent: ErrPersistence, code: connect.CodeUnimplemented, text: "The session storage in use does not " +
		"support that, so the request did not run."}
)

// NotFound is an operation that needs an existing record and addresses a record outside the caller's scope. A lookup that answers
// absence with an empty result does not return an error, so this error only comes from an operation that requires the record.
type NotFound struct {
	// Entity is the record type, such as session or admission, and ID is the record id
	Entity, ID string
	// Text replaces the usual sentence when it is set
	Text string
	kind *Kind
}

func (e *NotFound) Error() string {
	switch {
	case e.Text != "":
		return e.Text
	case e.ID == "":
		return "There is no such " + words(e.Entity) + ", so nothing was changed."
	}
	return "There is no " + words(e.Entity) + " " + e.ID + ", so nothing was changed."
}

// Is reports whether target is a kind above the error, or a NotFound for the same entity with the same id or with no id.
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

// RowMissing is a transcript write that found its session row gone, deleted under a live writer. The caller makes the row again and
// replays the write. errors.As also finds the NotFound for the session in its chain.
type RowMissing struct {
	Session string
}

func (e *RowMissing) Error() string {
	return strs.Capital(named("session", e.Session)) + " was deleted while a write to it ran, so the write was not saved."
}

func (e *RowMissing) Unwrap() error {
	return &NotFound{Entity: "session", ID: e.Session, Text: e.Error(), kind: ErrRowMissing}
}

// ExportTooLarge is a bounded export that refused to run because the session has more exportable messages than the limit the caller set.
type ExportTooLarge struct {
	Session string
	// Count is the number of exportable messages in the session, and Limit is the export cap
	Count, Limit int64
}

func (e *ExportTooLarge) Error() string {
	return fmt.Sprintf("The session %s has more than %s messages, the JSON export limit. Export it as Markdown with Export in /storage, "+
		"or raise Export limit there.", e.Session, strs.Number(float64(e.Limit)))
}

func (e *ExportTooLarge) Is(target error) bool { return ErrExportTooLarge.Is(target) }
func (e *ExportTooLarge) Cause() Cause         { return ErrExportTooLarge.Cause() }
func (e *ExportTooLarge) Unwrap() error        { return ErrExportTooLarge.wire(e.Error()) }

// Unsupported is an operation that needs a capability the session storage in use does not declare.
type Unsupported struct {
	Capability string
}

func (e *Unsupported) Error() string {
	return "The session storage in use does not support " + words(e.Capability) + ", so the request did not run."
}

func (e *Unsupported) Is(target error) bool { return ErrUnsupported.Is(target) }
func (e *Unsupported) Cause() Cause         { return ErrUnsupported.Cause() }
func (e *Unsupported) Unwrap() error        { return ErrUnsupported.wire(e.Error()) }

// CauseOf returns the bucket that the store's classification answers for err: the first cause other than CauseUnknown that an error in
// the chain declares. A chain without a declared cause gives CauseUnknown, and the store then classifies the driver error itself.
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

// walk visits err and the errors in its chain depth first, in the order errors.Is visits them, until visit returns true. It reports
// whether visit returned true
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

// words returns the entity in sentence form, with underscores as spaces, and "record" for an empty entity
func words(entity string) string {
	entity = strings.TrimSpace(strings.ReplaceAll(entity, "_", " "))
	if entity == "" {
		return "record"
	}
	return entity
}

// named returns the phrase a sentence uses for a record: the entity and its id, or "the" and the entity when the id is empty
func named(entity, id string) string {
	if id = strings.TrimSpace(id); id == "" {
		return "the " + words(entity)
	}
	return words(entity) + " " + id
}
