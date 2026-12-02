package contexts

import (
	"runtime/debug"
	runtimemetrics "runtime/metrics"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Least wait between two trims a closing session asks for, so many sessions that close at once give memory back once
const trimFloor = 5 * time.Second

// How long nothing must run before the memory is given back for the quiet that follows
const quietAfter = 5 * time.Minute

// Characters of one tool result from which the memory it took is given back once its batch is done
const LargeResult = 1_000_000

// What asks for the memory icebath let go of to be given back to the system
type Trimming struct {
	// Why, as the log says it: a session closed, a summary was stored, a tool gave a large result, nothing ran for a while
	Reason string
	// Asked by something that closed, which waits the short floor alone rather than Least wait, and is always said in the log
	Force bool
}

// Reasons memory is given back for
const (
	TrimClosed  = "a session closed"
	TrimSummary = "a summary was stored"
	TrimLarge   = "a tool gave a large result"
	TrimQuiet   = "nothing ran for a while"
)

// What the trims of this process came to
type Trimmed struct {
	// Times memory was given back, and the bytes the system took back in all
	Count    int
	Released int64
	// When it was last given back and why
	Last   time.Time
	Reason string
}

// The trims of this process and the quiet they wait for
type trimmer struct {
	mu sync.Mutex
	// When memory was last given back
	last time.Time
	done Trimmed
	// Says what runs in this process, empty when nothing does; nil until it is handed over, every while then counting as quiet
	busy func() string
	// Since when nothing has run, zero while something does, the quiet the memory was last given back for, and whether a session closed
	// since
	quiet, given time.Time
	closed       bool
}

// Takes what says what runs in this process, which the giving back of memory for a quiet waits on
func (c *Contexts) Quieting(busy func() string) {
	c.trims.mu.Lock()
	defer c.trims.mu.Unlock()
	c.trims.busy = busy
}

// Gives the memory this process holds and no longer uses back to the system, as the profile of the settings says: not while Give memory
// back is off, nor before Least wait passed since the last time, or the short floor for what closed. Whether any went back; what went is
// said in the log as Logged from and Logged once in let it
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
			Int64("resident_after", after.Resident).Dur("took", took).Msg("Memory icebath no longer used went back to the system")
	}
	return freed > 0
}

// Gives memory back for the quiet once nothing has run for five minutes, once in each stretch of quiet unless a session closed since:
// what the service of the trims does every minute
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

// What the trims of this process came to so far
func (c *Contexts) Trims() Trimmed {
	c.trims.mu.Lock()
	defer c.trims.mu.Unlock()
	return c.trims.done
}

// Bytes of the heap the Go runtime gave back to the system so far
func released() int64 {
	sample := []runtimemetrics.Sample{{Name: "/memory/classes/heap/released:bytes"}}
	runtimemetrics.Read(sample)
	if sample[0].Value.Kind() != runtimemetrics.KindUint64 {
		return 0
	}
	return int64(sample[0].Value.Uint64())
}
