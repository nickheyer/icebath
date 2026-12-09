package fault

import (
	"errors"

	"connectrpc.com/connect/v2"
)

// ReasonBusy is the StoreError reason for an overloaded store: a write that waited its whole patience for its turn.
const ReasonBusy = "busy"

var (
	// ErrTransient is a store failure that may succeed when the same operation runs again: disk I/O, an exhausted pool or contention
	ErrTransient = &Kind{parent: ErrPersistence, cause: CauseDisk, code: connect.CodeUnavailable, text: "The session database could " +
		"not finish the write, so nothing was saved. Try again."}
	// ErrContention is another writer holding the store or a lock on it. A wait and a retry may succeed, and it is the one transient
	// failure a waiter polls through. A kind of ErrTransient
	ErrContention = &Kind{parent: ErrTransient, cause: CauseLocked, text: "The session database is busy with another writer, so " +
		"nothing was saved. Try again in a moment."}
	// ErrDiskFull is a filesystem with no space left for another write. A kind of ErrTransient
	ErrDiskFull = &Kind{parent: ErrTransient, cause: CauseDisk, code: connect.CodeResourceExhausted, text: "The disk that holds the " +
		"session database is full, so icebath can't save to it. Free some space, then try again."}
	// ErrPermanent is a store failure that the same operation will meet again: constraint breakage, damage or an unsupported schema
	ErrPermanent = &Kind{parent: ErrPersistence, code: connect.CodeInternal, text: "The session database failed in a way that trying " +
		"again won't fix. Check it with Repair in /storage."}
	// ErrCorrupt is a store that reported damage. The operation did nothing. A kind of ErrPermanent
	ErrCorrupt = &Kind{parent: ErrPermanent, cause: CauseCorrupt, code: connect.CodeDataLoss, text: "The session database is damaged, " +
		"so nothing was saved. Repair it in /storage."}
	// ErrQuarantined is structural damage. The handle refuses every write for the rest of its life and the store health is latched,
	// and the agent sets its unsaved messages aside on this failure and on ErrReplaced. A kind of ErrCorrupt
	ErrQuarantined = &Kind{parent: ErrCorrupt, text: "The session database is damaged beyond its search index, so icebath saves " +
		"nothing more to it. Repair it in /storage."}
	// ErrMalformedSchema is a schema catalog that is malformed but repairable. The stored rows are intact and the health is not
	// latched. A kind of ErrCorrupt
	ErrMalformedSchema = &Kind{parent: ErrCorrupt, text: "The session database schema is damaged, but the sessions in it are intact. " +
		"Repair it in /storage."}
	// ErrIndexCorrupt is damage confined to the search index. The stored rows are intact, the health is not latched, and an index
	// rebuild recovers. A kind of ErrCorrupt
	ErrIndexCorrupt = &Kind{parent: ErrCorrupt, cause: CauseIndex, text: "The session search index is damaged, but the messages are " +
		"intact. Rebuild it with Repair in /storage."}
	// ErrDrift is a store that lags the declared schema, with a table or column missing that a browse could not add. Only physical
	// admin operations return it. A kind of ErrPermanent
	ErrDrift = &Kind{parent: ErrPermanent, text: "The session database lacks tables or columns that icebath needs, and they could " +
		"not be added. Repair it in /storage."}
	// ErrUnavailable is a store that cannot be reached or opened at all, so the operation outcome cannot be reported
	ErrUnavailable = &Kind{parent: ErrPersistence, code: connect.CodeUnavailable, text: "icebath can't reach or open the session " +
		"database. Check that its folder exists and that your user can write to it, then try again."}
	// ErrReplaced is a database file replaced underneath a live handle. The handle is fenced and the process opens the store again,
	// and the agent sets its unsaved messages aside on this failure
	ErrReplaced = &Kind{parent: ErrPersistence, cause: CauseReplaced, code: connect.CodeFailedPrecondition, text: "The session " +
		"database was replaced while icebath had it open, so icebath saves nothing more to it. Restart icebath so it opens the file " +
		"that is there now."}
	// ErrDeletedWAL is a live process holding a deleted write-ahead log generation. A write through this handle would split the log,
	// so writes stop until every holder exits. A kind of ErrReplaced
	ErrDeletedWAL = &Kind{parent: ErrReplaced, cause: CauseDeletedWAL, text: "Another icebath process still holds an old copy of " +
		"the session database write-ahead log, so icebath stopped saving to keep the file safe. Nothing is lost. Quit every icebath " +
		"process, then start icebath again, and keep the -wal file."}
)

// StoreError is a store failure that translates a driver error into a kind under ErrTransient, ErrPermanent, ErrUnavailable or
// ErrReplaced. A store returns a StoreError in place of every driver error, so no driver error crosses the store boundary without
// its kind, and errors.As still finds the driver error in its chain.
type StoreError struct {
	// Kind is the class of the failure. A nil Kind is ErrPermanent, the store answer for a failure it cannot place
	Kind *Kind
	// Text replaces the usual sentence for Kind when it is set
	Text string
	// Reason is ReasonBusy for an overloaded store
	Reason string
	// Err is the driver error the failure translates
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

// Unwrap returns the service error for the failure, then the driver error when there is one.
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

// Contention returns ErrContention with ReasonBusy for a write that gave up waiting for another writer, with the text the user reads
// and the driver error.
func Contention(text string, err error) *StoreError {
	return &StoreError{Kind: ErrContention, Text: text, Reason: ReasonBusy, Err: err}
}

// Drift is a store that lags the declared schema and could not catch up, returned by physical admin operations only.
type Drift struct {
	// Text is the sentence the user reads. The usual sentence of ErrDrift applies when it is empty
	Text string
	// Owned reports whether a live process owns the store, so the browse left the store unwritten and restarting that process brings
	// the store up to date
	Owned bool
	// Err is the error the drift check met, when there is one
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

// Unwrap returns the service error for the drift, then the error the check met when there is one.
func (e *Drift) Unwrap() []error {
	wire := ErrDrift.wire(e.Error())
	if e.Err == nil {
		return []error{wire}
	}
	return []error{wire, e.Err}
}

// StoreFailure reports whether err is a store failure that a settlement retry loop runs again: a kind under ErrTransient, ErrPermanent,
// ErrUnavailable or ErrReplaced. A chain that has a Refusal is never one, because a refusal is a verdict and not a failure.
func StoreFailure(err error) bool {
	if errors.Is(err, ErrRefusal) {
		return false
	}
	return errors.Is(err, ErrTransient) || errors.Is(err, ErrPermanent) || errors.Is(err, ErrUnavailable) || errors.Is(err, ErrReplaced)
}
