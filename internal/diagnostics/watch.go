package diagnostics

import (
	"context"
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Minimum window for measuring heap growth rate.
	lookEvery = 10 * time.Second
	// quietFor outlasts the runtime's forced GC every two minutes.
	quietFor = 150 * time.Second
	// Live heap floor for rapid-growth warnings (halved when high threshold is small).
	warnFloor = 600 << 20
	// Heap budget fractions for cache shedding/dumping (highShare) and clean shutdown (lastShare).
	highShare = 0.70
	lastShare = 0.88
	// Fallback system memory when the OS reports none.
	assumed = 8 << 30
	// Warmup period, minimum span, sampling interval, and ring capacity for growth tracking.
	growthWarmup = 5 * time.Minute
	growthBase   = 10 * time.Minute
	sampleEvery  = time.Minute
	maxSamples   = 60
)

// Levels stores the memory monitor byte thresholds and their sources.
type Levels struct {
	// Warn/Step trigger rapid-growth warnings, High clears caches and writes a dump, and Last dumps and exits.
	Warn, Step, High, Last int64
	// Set is true when High comes from a user-configured Cache limit.
	Set bool
	// Computed live-heap budget and its source description.
	Budget int64
	From   string
	// Configured Go memory limit and detected host/cgroup memory (0 if unknown).
	GoLimit, Memory int64
	// GOGC target percentage (-1 if GC is disabled).
	Percent int64
}

// Levels computes current memory thresholds from GOMEMLIMIT, host memory, GOGC, and Cache limit.
func (d *Diagnostics) Levels() Levels {
	l := Levels{Percent: 100}
	if limit := debug.SetMemoryLimit(-1); limit > 0 && limit < math.MaxInt64 {
		l.GoLimit = limit
	}
	if memory, ok := proc.ReadMemory(); ok {
		l.Memory = memory.Total
	}
	gogc := []metrics.Sample{{Name: "/gc/gogc:percent"}}
	metrics.Read(gogc)
	if gogc[0].Value.Kind() == metrics.KindUint64 {
		// Disabled GC reports ^uint64(0) in runtime/metrics.
		if l.Percent = -1; gogc[0].Value.Uint64() <= math.MaxInt32 {
			l.Percent = int64(gogc[0].Value.Uint64())
		}
	}
	hard, from := l.Memory, "system memory"
	if hard <= 0 {
		hard, from = assumed, "assumed 8 GB (system memory unavailable)"
	}
	if l.GoLimit > 0 && l.GoLimit <= hard {
		l.Budget, l.From = l.GoLimit, "GOMEMLIMIT"
	} else {
		growth := 1.0
		if l.Percent >= 0 {
			growth += float64(l.Percent) / 100
		}
		l.Budget, l.From = int64(float64(hard)/growth), from
	}
	l.High, l.Last = int64(float64(l.Budget)*highShare), int64(float64(l.Budget)*lastShare)
	if set := cast.ToInt64(d.config.Get(diagnosticsconfig.MemoryHigh)); set > 0 {
		l.High, l.Set = set, true
		l.Last = max(l.Last, int64(float64(set)*lastShare/highShare))
	}
	l.Warn = min(int64(warnFloor), l.High/2)
	l.Step = max(l.Warn/4, 1)
	return l
}

// Reached returns a short label describing the high threshold for status and warning messages.
func (l Levels) Reached() string {
	if l.Set {
		return "Cache limit of " + strs.Size(float64(l.High))
	}
	return strs.Number(highShare*100) + "% of the limit"
}

// snapshot stores point-in-time process memory measurements in bytes.
type snapshot struct {
	// Live heap after the latest GC, or allocated heap before the first GC.
	heap int64
	// Allocated heap (including uncollected objects) and total memory retained by the Go runtime.
	used, held int64
	// Resident set size, or retained runtime memory if OS RSS is unavailable.
	resident int64
}

// snapshotNames lists runtime/metrics keys read for each snapshot.
var snapshotNames = []string{"/gc/heap/live:bytes", "/gc/cycles/total:gc-cycles", "/memory/classes/heap/objects:bytes",
	"/memory/classes/total:bytes", "/memory/classes/heap/released:bytes"}

// Heap returns the current live heap size in bytes.
func (d *Diagnostics) Heap() int64 {
	return measured().heap
}

// measured reads current heap and resident memory metrics.
func measured() snapshot {
	samples := make([]metrics.Sample, len(snapshotNames))
	for i, name := range snapshotNames {
		samples[i].Name = name
	}
	metrics.Read(samples)
	value := func(i int) int64 {
		if samples[i].Value.Kind() != metrics.KindUint64 {
			return 0
		}
		return int64(min(samples[i].Value.Uint64(), math.MaxInt64))
	}
	s := snapshot{heap: value(0), used: value(2), held: value(3) - min(value(4), value(3)), resident: proc.ReadSelf().Resident}
	if value(1) == 0 {
		s.heap = s.used
	}
	if s.resident <= 0 {
		s.resident = s.held
	}
	return s
}

// watching tracks state across memory monitor checks.
type watching struct {
	// Baseline heap and timestamp for growth detection (-1 before the first check).
	last int64
	at   time.Time
	// Whether a rapid-growth warning is active above Warn.
	warned bool
	// Thresholds already triggered since dropping below High, and last high-threshold dump time.
	acted  map[Trigger]bool
	dumped time.Time
	// Whether last recorded allocated heap instead of post-GC live heap.
	inUse bool
}

// watch checks heap usage after each GC (or every lookEvery when idle) while Memory monitor is enabled.
func (d *Diagnostics) watch(ctx context.Context) {
	w := watching{last: -1, acted: map[Trigger]bool{}}
	cycles := collections(ctx)
	// If no GC occurs for quietFor, fall back to reading allocated heap.
	quiet := time.NewTimer(quietFor)
	defer quiet.Stop()
	for {
		inUse := false
		select {
		case <-ctx.Done():
			return
		case <-cycles:
			quiet.Reset(quietFor)
		case <-quiet.C:
			quiet.Reset(lookEvery)
			inUse = true
		}
		now := time.Now()
		s := measured()
		d.recordSample(now, s)
		if !d.config.GetBool(diagnosticsconfig.Watch) {
			w = watching{last: -1, acted: map[Trigger]bool{}}
			continue
		}
		d.look(&w, s, now, inUse)
	}
}

// sentinel is a 32-byte object used with runtime.AddCleanup to detect GC cycles without landing in the tiny allocator.
type sentinel struct{ _ [32]byte }

// collections returns a channel signaled after each garbage collection until ctx is canceled.
func collections(ctx context.Context) <-chan struct{} {
	cycles := make(chan struct{}, 1)
	var arm func()
	arm = func() {
		runtime.AddCleanup(new(sentinel), func(struct{}) {
			if ctx.Err() != nil {
				return
			}
			select {
			case cycles <- struct{}{}:
			default:
			}
			arm()
		}, struct{}{})
	}
	arm()
	return cycles
}

// look evaluates growth warnings, high-threshold cache shedding/dumping, and final-threshold shutdown.
func (d *Diagnostics) look(w *watching, s snapshot, now time.Time, inUse bool) {
	l := d.Levels()
	if inUse {
		s.heap = s.used
	}
	// Reset growth baseline when switching between live heap and allocated heap.
	if inUse != w.inUse {
		w.last, w.inUse = -1, inUse
	}
	grew := false
	if w.last >= 0 {
		if elapsed := now.Sub(w.at); elapsed >= lookEvery {
			grew = float64(s.heap-w.last)*float64(lookEvery)/float64(elapsed) >= float64(l.Step)
			w.last, w.at = s.heap, now
		}
	} else {
		w.last, w.at = s.heap, now
	}
	if s.heap < l.High {
		switch {
		case !w.warned && s.heap >= l.Warn && grew:
			w.warned = true
			d.growing(s)
		case s.heap < l.Warn:
			w.warned = false
		}
	}
	var level Trigger
	switch {
	case s.heap >= l.Last:
		level = Last
	case s.heap >= l.High:
		level = High
	default:
		clear(w.acted)
		return
	}
	if w.acted[level] || level == High && !w.dumped.IsZero() && now.Sub(w.dumped) < max(d.config.GetDuration(diagnosticsconfig.DumpPause), 0) {
		return
	}
	w.acted[level], w.dumped = true, now
	d.shed(level == Last)
	debug.FreeOSMemory()
	dump, err := d.Dump(level)
	if err != nil {
		log.Error().Err(err).Msg("Memory monitor failed to write dump")
	}
	if level == Last {
		d.quit(s, l, dump)
		return
	}
	log.Warn().Int64("heap", s.heap).Int64("high", l.High).Bool("set", l.Set).Int64("budget", l.Budget).Str("dump", dump.Main()).
		Msg("Memory monitor reached high threshold, cleared caches, and wrote dump")
	d.say("Memory use reached " + strs.Size(float64(s.heap)) + " live heap (" + l.Reached() + "). Caches were cleared. " +
		dumped(dump))
}

// growing logs and broadcasts a rapid-growth warning.
func (d *Diagnostics) growing(s snapshot) {
	log.Warn().Int64("heap", s.heap).Int64("resident", s.resident).Msg("Memory usage growing rapidly")
	d.say("Memory usage is growing rapidly (" + strs.Size(float64(s.heap)) + " live heap). Run /heapdump to write a memory dump.")
}

// shed invokes registered cache-shedding callbacks.
func (d *Diagnostics) shed(all bool) {
	d.mu.Lock()
	shedders := d.shedders
	d.mu.Unlock()
	for _, shed := range shedders {
		shed(all)
	}
}

// quit records the shutdown error, logs it, notifies active sessions, and invokes the shutdown callback.
func (d *Diagnostics) quit(s snapshot, l Levels, dump Dump) {
	ended := &Ended{Heap: s.heap, Resident: s.resident, Dump: dump.Main()}
	log.Error().Int64("heap", s.heap).Int64("resident", s.resident).Int64("budget", l.Budget).Str("dump", dump.Main()).
		Msg("icebath exiting because memory approached limit")
	d.say(ended.Error())
	d.mu.Lock()
	d.ended = ended
	end := d.end
	d.mu.Unlock()
	if end != nil {
		end()
	}
}

// dumped formats the dump outcome as a sentence.
func dumped(dump Dump) string {
	if dump.Main() == "" {
		return "Failed to write dump."
	}
	return "Dump saved to " + dump.Main() + "."
}
