package contexts

import (
	"runtime/debug"
	runtimemetrics "runtime/metrics"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// trimFloor is the minimum interval between forced memory trims when sessions close concurrently.
const trimFloor = 5 * time.Second

// quietAfter is the idle duration required before automatic memory trimming runs.
const quietAfter = 5 * time.Minute

// LargeResult is the character threshold above which a tool result batch triggers memory trimming.
const LargeResult = 1_000_000

// Trimming configures a memory release request.
type Trimming struct {
	// Reason describes what triggered the trim in log output.
	Reason string
	// Force bypasses the configured cooldown (using trimFloor) and always logs the trim.
	Force bool
}

// Standard Trim reason labels.
const (
	TrimClosed  = "a session closed"
	TrimSummary = "a summary was stored"
	TrimLarge   = "a tool gave a large result"
	TrimQuiet   = "nothing ran for a while"
)

// Trimmed summarizes cumulative process memory trim statistics.
type Trimmed struct {
	// Count and Released track total trims and bytes returned to the OS.
	Count    int
	Released int64
	// Last and Reason record the timestamp and trigger of the most recent trim.
	Last   time.Time
	Reason string
}

// trimmer coordinates rate-limited heap release and idle-time detection.
type trimmer struct {
	mu sync.Mutex
	// last records the timestamp of the most recent trim.
	last time.Time
	done Trimmed
	// busy returns a non-empty status string while work is active, or nil before initialization.
	busy func() string
	// quiet marks when the process became idle; given marks the idle period already trimmed; closed forces re-trimming after session close.
	quiet, given time.Time
	closed       bool
}

// Quieting registers the busy-check callback used by Tidy to detect idle periods.
func (c *Contexts) Quieting(busy func() string) {
	c.trims.mu.Lock()
	defer c.trims.mu.Unlock()
	c.trims.busy = busy
}

// Trim returns unused Go heap memory to the OS via debug.FreeOSMemory when enabled and past the cooldown.
// Reports whether any heap bytes were released.
func (c *Contexts) Trim(cfg *config.Config, ask Trimming) bool {
	if !cfg.GetBool(contextsconfig.TrimEnabled) {
		return false
	}
	t := &c.trims
	t.mu.Lock()
	defer t.mu.Unlock()
	if ask.Reason == TrimClosed {
		t.closed = true
	}
	wait := max(cfg.GetDuration(contextsconfig.TrimCooldown), 0)
	if ask.Force {
		wait = trimFloor
	}
	now := time.Now()
	if !t.last.IsZero() && now.Sub(t.last) < wait {
		return false
	}
	t.last = now
	before, held := proc.ReadSelf(), released()
	debug.FreeOSMemory()
	after, freed := proc.ReadSelf(), released()-held
	took := time.Since(now)
	t.done.Count++
	t.done.Last, t.done.Reason = now, ask.Reason
	if freed > 0 {
		t.done.Released += freed
	}
	every := max(cfg.GetInt(contextsconfig.TrimLogEvery), 1)
	least := max(cast.ToFloat64(cfg.Get(contextsconfig.TrimLogLeast)), 0) * (1 << 20)
	change := float64(after.Resident - before.Resident)
	if ask.Force || t.done.Count%every == 0 && (before.Resident < 0 || after.Resident < 0 || change >= least || -change >= least) {
		log.Info().Str("reason", ask.Reason).Int64("released", max(freed, 0)).Int64("resident_before", before.Resident).
			Int64("resident_after", after.Resident).Dur("took", took).Msg("Released unused Go heap memory to the OS")
	}
	return freed > 0
}

// Tidy triggers a forced memory trim once the process has been idle for quietAfter (or after a session close during idle).
func (c *Contexts) Tidy() {
	t := &c.trims
	t.mu.Lock()
	busy, now := t.busy, time.Now()
	running := busy != nil && busy() != ""
	switch {
	case running:
		t.quiet = time.Time{}
	case t.quiet.IsZero():
		t.quiet = now
	}
	due := !running && now.Sub(t.quiet) >= quietAfter && (!t.quiet.Equal(t.given) || t.closed)
	if due {
		t.given, t.closed = t.quiet, false
	}
	t.mu.Unlock()
	if due {
		c.Trim(c.config, Trimming{Reason: TrimQuiet, Force: true})
	}
}

// Trims returns a snapshot of cumulative process memory trim statistics.
func (c *Contexts) Trims() Trimmed {
	c.trims.mu.Lock()
	defer c.trims.mu.Unlock()
	return c.trims.done
}

// released reads the Go runtime's cumulative heap bytes released to the OS.
func released() int64 {
	sample := []runtimemetrics.Sample{{Name: "/memory/classes/heap/released:bytes"}}
	runtimemetrics.Read(sample)
	if sample[0].Value.Kind() != runtimemetrics.KindUint64 {
		return 0
	}
	return int64(sample[0].Value.Uint64())
}
