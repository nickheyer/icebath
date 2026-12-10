package sessions

import "context"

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
}

// Health reports store readiness without creating, migrating, or repairing the database.
type Health interface {
	// State returns the in-memory latched state without touching disk.
	State() State
	// Probe performs a non-mutating readiness check, latching StateCorrupt if structural corruption is detected.
	Probe(ctx context.Context) Probe
}
