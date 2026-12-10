package monitoring

import (
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Levels of the host memory pressure, from the memory this computer, or the control group that bounds this process, has free for new work.
// Unknown is a reading that failed, which never reads as fine
const (
	PressureOK       = "ok"
	PressureElevated = "elevated"
	PressureCritical = "critical"
	PressureUnknown  = "unknown"
)

// The levels in the order a gauge lists them
var PressureLevels = []string{PressureOK, PressureElevated, PressureCritical, PressureUnknown}

// The levels under ok, worst first: a level holds when the memory free for new work is under its floor or under its share of the memory
var pressureTiers = []struct {
	level string
	floor int64
	share float64
}{
	{PressureCritical, 64 << 20, 0.05},
	{PressureElevated, 128 << 20, 0.15},
}

// Pressure returns the level of a reading of proc.ReadMemory: critical under 64 MiB or 5% free, elevated under 128 MiB or 15% free, else
// ok, and unknown for a reading that failed
func Pressure(m proc.Memory, ok bool) string {
	if !ok || m.Available < 0 {
		return PressureUnknown
	}
	for _, tier := range pressureTiers {
		if m.Available < tier.floor || m.Total > 0 && float64(m.Available) < tier.share*float64(m.Total) {
			return tier.level
		}
	}
	return PressureOK
}

// How long one reading of the host memory serves the pressure gauge, as every collection reads each measure apart
const pressureFresh = time.Second

// The pressure gauge's last reading and when it was taken
type pressureMemo struct {
	mu    sync.Mutex
	at    time.Time
	level string
}

// The one reading of the host memory pressure the gauge shares across collections, as the gauge's list is built anew for each
var hostPressure pressureMemo

// Level of the host memory pressure now, read again once the last reading is pressureFresh old. The reading runs outside the lock, so two
// callers that find it old at once may both read
func (p *pressureMemo) read() string {
	now := time.Now()
	p.mu.Lock()
	if !p.at.IsZero() && now.Sub(p.at) < pressureFresh && !now.Before(p.at) {
		level := p.level
		p.mu.Unlock()
		return level
	}
	p.mu.Unlock()
	level := Pressure(proc.ReadMemory())
	p.mu.Lock()
	p.level, p.at = level, now
	p.mu.Unlock()
	return level
}
