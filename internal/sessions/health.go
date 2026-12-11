package sessions

import (
	"context"
	"errors"
	"time"
)

// State represents a store's in-memory latched health state.
type State string

const (
	// StateOK indicates no structural corruption has been observed in this process.
	StateOK State = "ok"
	// StateCorrupt indicates structural corruption was observed and remains latched until restart, repair, or restore.
	StateCorrupt State = "corrupt"
)

// ProbeStatus represents the readiness status returned by Health.Probe.
type ProbeStatus string

const (
	// ProbeOK indicates the store is readable or uninitialized.
	ProbeOK ProbeStatus = "ok"
	// ProbeDegraded indicates the store is latched corrupt or failed a probe read.
	ProbeDegraded ProbeStatus = "degraded"
)

// Probe detail strings compared by clients.
const (
	// DetailUninitialized indicates the store file does not exist yet.
	DetailUninitialized = "not initialized"
	// DetailCorrupt indicates structural database corruption.
	DetailCorrupt = "corrupt"
)

// Probe contains the status and detail from a store readiness check.
type Probe struct {
	// Status is ProbeOK or ProbeDegraded.
	Status ProbeStatus
	// Detail is DetailUninitialized, DetailCorrupt, an error category on read failure, or "" on success.
	Detail string
	// Err is the read failure as the store classifies it (a fault.StoreError where it knows the cause), or nil.
	Err error
}

// Health reports store readiness without creating, migrating, or repairing the database.
type Health interface {
	// State returns the in-memory latched state without touching disk.
	State() State
	// Probe performs a non-mutating readiness check, latching StateCorrupt if structural corruption is detected.
	Probe(ctx context.Context) Probe
}

// OpenStatus is the state of a store's attempts to open its file.
type OpenStatus string

const (
	// OpenOK indicates the store is open or has not failed to open.
	OpenOK OpenStatus = "ok"
	// OpenRetrying indicates an open failed and its backoff has passed, so the next use of the store tries again.
	OpenRetrying OpenStatus = "retrying"
	// OpenUnavailable indicates an open failed and the store refuses uses until its backoff passes.
	OpenUnavailable OpenStatus = "unavailable"
)

// Opening describes a store whose file could not be opened. The store retries after a backoff that doubles from one second up to one
// minute, so a broken file never turns every request into a fresh open attempt.
type Opening struct {
	Status OpenStatus
	// Failures counts consecutive failed opens.
	Failures int
	// Retry is when the next attempt may run.
	Retry time.Time
	// Reason is the latest open failure, and Err the same failure as the store classifies it (a fault.StoreError where it knows the
	// cause).
	Reason string
	Err    error
}

// Opener is the optional store capability reporting its open attempts.
type Opener interface {
	Opening() Opening
}

// ErrUnopened matches errors from a store whose file could not be opened. Nothing about the rows of a write that meets it is wrong and
// the store keeps retrying the open, so the transcript backlog holds such writes instead of setting them aside.
var ErrUnopened = errors.New("The session database could not be opened.")

type unopened struct{ error }

func (u unopened) Is(target error) bool { return target == ErrUnopened }
func (u unopened) Unwrap() error        { return u.error }

// Unopened wraps err from a failed open so errors.Is matches ErrUnopened while err and its kinds stay in the chain. It returns nil for a
// nil err.
func Unopened(err error) error {
	if err == nil {
		return nil
	}
	return unopened{err}
}
