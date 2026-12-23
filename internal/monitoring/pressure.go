package monitoring

import (
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Host memory pressure levels derived from available memory; PressureUnknown indicates a failed read.
const (
	PressureOK       = "ok"
	PressureElevated = "elevated"
	PressureCritical = "critical"
	PressureUnknown  = "unknown"
)

// PressureLevels lists memory pressure levels in display order.
var PressureLevels = []string{PressureOK, PressureElevated, PressureCritical, PressureUnknown}

// pressureTiers defines non-OK pressure thresholds, ordered from worst to best.
var pressureTiers = []struct {
	level string
	floor int64
	share float64
}{
	{PressureCritical, 64 << 20, 0.05},
	{PressureElevated, 128 << 20, 0.15},
}

// Pressure classifies proc.ReadMemory as critical (<64 MiB or <5% free), elevated (<128 MiB or <15% free), ok, or unknown.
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

// pressureFresh caches host memory pressure readings across metric reads within one second.
const pressureFresh = time.Second

// pressureMemo caches the latest memory pressure level.
type pressureMemo struct {
	mu    sync.Mutex
	at    time.Time
	level string
}

// hostPressure caches the shared host memory pressure reading.
var hostPressure pressureMemo

// read returns the cached pressure level or refreshes it outside the lock when stale.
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
