package sessions

import "context"

// State is a store's latched state, which the process keeps in memory and never writes to the store.
type State string

const (
	// StateOK means that no reader or writer in this process has met structural damage in the store
	StateOK State = "ok"
	// StateCorrupt means a reader or writer in this process met structural damage in the store. The state stays until the process
	// restarts, or until a repair or restore in this process replaces the file and verifies the new one
	StateCorrupt State = "corrupt"
)

// ProbeStatus is the readiness answer from a probe.
type ProbeStatus string

const (
	// ProbeOK means the probe read succeeded, or the store has no file yet
	ProbeOK ProbeStatus = "ok"
	// ProbeDegraded means the store is latched as damaged or the probe read failed
	ProbeDegraded ProbeStatus = "degraded"
)

// Clients compare these probe details as strings
const (
	// DetailUninitialized is the detail while the store has no file yet
	DetailUninitialized = "not initialized"
	// DetailCorrupt is the detail once the store is latched as damaged or the probe read found structural damage
	DetailCorrupt = "corrupt"
)

// Probe is one readiness check result.
type Probe struct {
	// Status is ProbeOK or ProbeDegraded
	Status ProbeStatus
	// Detail is DetailUninitialized while the store has no file yet, DetailCorrupt once damage was found, the kind of error that failed
	// any other read, and empty when the read succeeded
	Detail string
}

// Health reports how the store is doing, without opening, creating, migrating or repairing the store.
type Health interface {
	// State returns the latched state. It reads only this process's memory and never touches the store file
	State() State
	// Probe checks whether the store can be read now. A store with no file yet answers ProbeOK with DetailUninitialized, and the
	// probe does not create the file. A latched store answers ProbeDegraded with DetailCorrupt. In every other case the probe runs one
	// read that never creates or migrates anything. A read that meets structural damage latches the state and answers ProbeDegraded
	// with DetailCorrupt, and any other failed read answers ProbeDegraded with the kind of error in Detail
	Probe(ctx context.Context) Probe
}
