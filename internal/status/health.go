package status

import (
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/install"
)

// Lifecycle states of the process that answers a health read.
const (
	// The process has not started serving yet
	Starting = "starting"
	// The process serves its address
	Serving = "running"
	// The process began to stop
	Draining = "draining"
)

// Health is the live health of this process, read by the Health RPC, the public /api/status route, and outbound status reports.
type Health struct {
	// True while this process answers
	Running bool
	// Lifecycle state (Starting, Serving, Draining), or empty when no registrant knows it
	State string
	// Bounded code for why the previous server life ended, or empty
	ExitReason string
	// Chat app connections keyed by platform name, or profile:platform for a chat app served for another profile
	Platforms map[string]Platform
	// Release version, or a development build label
	Version string
	// Memory and disk readouts, nil when no registrant reads them
	Memory *Memory
	Disk   *Disk
	// Outbound status report delivery, nil when no reporter is registered
	Delivery *Delivery
}

// Platform is the health of one chat app connection.
type Platform struct {
	// Lifecycle state such as connected, connecting, retrying, or fatal
	State string
	// Bounded snake_case failure code, or empty
	Code string
	// True when the connection waits for the owner to act
	Attention bool
	// When the current retry streak began, and when the state last changed (zero when unknown)
	Retrying, Updated time.Time
	// Failure text, never shown to an unauthenticated caller
	Problem string
}

// Memory is the host memory readout and the memory verdict on the previous server life.
type Memory struct {
	// Pressure level from monitoring.Pressure
	Pressure string
	// Own resident memory, host total and available memory, and swap in use, in bytes (-1 when unknown)
	Resident, Total, Available, Swap int64
	// When the readout was taken
	Sampled time.Time
	// The previous server life ended without an exit path, with critical host memory at its last sample, by a watchdog, or by a
	// watchdog while the host was critically short of memory
	Unclean, SuspectedOOM, Watchdog, Starved bool
	// "cgroup" or "host" when the kernel killed a process for memory as the previous life died, otherwise empty
	OOMKill string
	// When this server life started, as an ISO 8601 timestamp, for comparison only
	Boot string
	// Linux pressure stall readouts, nil where the system does not report them
	MemoryStall, IOStall *Stall
}

// Stall holds Linux pressure stall percentages for one resource over 10 and 60 seconds.
type Stall struct {
	SomeAvg10, SomeAvg60, FullAvg10, FullAvg60 float64
}

// Disk is the readout of the volume holding the settings folder.
type Disk struct {
	// Pressure level from DiskPressure
	Pressure string
	// Total and free bytes (-1 when unknown)
	Total, Free int64
}

// Used returns the used share of the volume in percent, or -1 when unknown.
func (d Disk) Used() float64 {
	if d.Total <= 0 || d.Free < 0 {
		return -1
	}
	return float64(d.Total-min(d.Free, d.Total)) * 100 / float64(d.Total)
}

// Delivery describes outbound status report delivery.
type Delivery struct {
	// A valid report address is set, and this process holds the one-sender lock for it
	Enabled, Sender bool
	// Outcome of the last report and the HTTP status of its reply (0 when none came back)
	Outcome string
	Code    int
	// When the last report went out and when the next beat is due
	Last, Next time.Time
	// Report interval in force
	Interval time.Duration
	// Random identity of this process in its reports, and the sequence number of the last report built
	Boot string
	Seq  int64
	// Why reports are off, held, or standing by
	Note string
	// A report address is set but cannot be used
	Malformed bool
}

// Healthy is implemented by registrants that contribute to the live health of this process.
type Healthy interface {
	// Health fills the fields the registrant knows. It must not block on the network.
	Health(ctx context.Context, health *Health)
}

// Health collects the live health of this process from registered Healthy registrants in registration order.
func (s *Status) Health(ctx context.Context) Health {
	health := Health{Running: true, Platforms: map[string]Platform{}, Version: install.Running().Shown()}
	for _, registrant := range s.all() {
		if healthy, ok := registrant.(Healthy); ok {
			healthed(ctx, healthy, &health)
		}
	}
	return health
}

// healthed invokes healthy.Health and recovers from panics so one broken registrant leaves the others' fields in place.
func healthed(ctx context.Context, healthy Healthy, health *Health) {
	defer func() {
		if p := recover(); p != nil {
			log.Error().Str("part", fmt.Sprintf("%T", healthy)).Str("panic", fmt.Sprint(p)).Msg("A health reader panicked")
		}
	}()
	healthy.Health(ctx, health)
}
