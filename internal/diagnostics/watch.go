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

	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Shortest time the memory watch measures growth over, which it counts per this time
	lookEvery = 10 * time.Second
	// quietFor outlasts the runtime's forced collection every two minutes.
	quietFor = 150 * time.Second
	// Live heap from which fast growth is worth a warning, lowered to half of the high level where the budget is small
	warnFloor = 600 << 20
	// Shares of the budget of the heap at which the watch acts: caches go and a dump is written at the high level, and at the last a dump
	// is written and the process ends
	highShare = 0.70
	lastShare = 0.88
	// Memory assumed where the system says nothing of it
	assumed = 8 << 30
	// Warmup before memory samples are recorded, minimum post-warmup span for growth reporting, and sampling ring limits
	growthWarmup = 5 * time.Minute
	growthBase   = 10 * time.Minute
	sampleEvery  = time.Minute
	maxSamples   = 60
)

// Live heap sizes the watch acts at, in bytes, with the bounds they come from
type Levels struct {
	// Fast growth is warned of from Warn up, when the heap grew by Step or more since the look before. Caches go and a dump is written at
	// High, and the process ends at Last
	Warn, Step, High, Last int64
	// High is the Cache limit a user set rather than a share of Budget
	Set bool
	// What the live heap may come to, and what says so, as a user reads it
	Budget int64
	From   string
	// The memory limit of the Go runtime, and the memory of this computer or of the control group it runs in. Zero for none known
	GoLimit, Memory int64
	// How far the heap grows past what is live before the collector runs, in percent, -1 with the collector off
	Percent int64
}

// The levels of this process now: the budget is the memory limit of the Go runtime where one is set within what the computer has, as the
// collector then holds the whole process under it, otherwise the memory of the computer or of its control group divided by the growth the
// collector allows between two collections, as that bounds what the process holds rather than what is live. A Cache limit that is set
// is the high level, and the warning level follows it. The process still ends no lower than the system's last level, and stays the usual
// ratio above a Cache limit set higher than the system's high level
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
		// A collector switched off reads as minus one widened to the whole range
		if l.Percent = -1; gogc[0].Value.Uint64() <= math.MaxInt32 {
			l.Percent = int64(gogc[0].Value.Uint64())
		}
	}
	hard, from := l.Memory, "this computer's memory"
	if hard <= 0 {
		hard, from = assumed, "an assumed 8 GB because the system does not report its memory"
	}
	if l.GoLimit > 0 && l.GoLimit <= hard {
		l.Budget, l.From = l.GoLimit, "the Go memory limit, GOMEMLIMIT"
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

// The high level as a user reads it after "at" or "above": the share of the limit, or the Cache limit that was set
func (l Levels) Reached() string {
	if l.Set {
		return "the Cache limit of " + strs.Size(float64(l.High))
	}
	return strs.Number(highShare*100) + "% of the limit"
}

// Memory of the process at one moment, in bytes
type snapshot struct {
	// Heap the last collection found live, what is allocated before the first one ran
	heap int64
	// Heap allocated, dead objects counted until they are swept, and what the Go runtime holds of the system
	used, held int64
	// Resident, or what the runtime holds where the system says nothing of it
	resident int64
}

// Names of the runtime's metrics a snapshot reads, in the order it takes them
var snapshotNames = []string{"/gc/heap/live:bytes", "/gc/cycles/total:gc-cycles", "/memory/classes/heap/objects:bytes",
	"/memory/classes/total:bytes", "/memory/classes/heap/released:bytes"}

// Live heap of this process now, in bytes
func (d *Diagnostics) Heap() int64 {
	return measured().heap
}

// The heap and resident memory now, read without stopping the program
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

// What the watch knows between its looks
type watching struct {
	// last is the base heap for growth, measured at at. It is negative before the first look, so a large start never counts as growth
	last int64
	at   time.Time
	// Fast growth was warned of, and the heap has not gone under the level of the warning since
	warned bool
	// Levels that acted since the heap was last under the high level, and when a dump of the high level was last written
	acted  map[Trigger]bool
	dumped time.Time
	// inUse tells whether last measured the heap in use rather than the live heap.
	inUse bool
}

// watch looks after each garbage collection while the context runs and Memory monitor is on, acting on the level the heap is at. The live
// heap it reads changes at a collection alone, and an idle process collects only now and then.
func (d *Diagnostics) watch(ctx context.Context) {
	w := watching{last: -1, acted: map[Trigger]bool{}}
	cycles := collections(ctx)
	// With no collection for quietFor, the collector is off, so the heap in use is read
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

// sentinel is a cleanup's object, and each cleanup reports a collection. It is too large for the tiny allocator, which may keep it beside
// live objects.
type sentinel struct{ _ [32]byte }

// collections returns a channel told after each garbage collection until the context ends.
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

// One look: fast growth under the high level is warned of once, until the heap went under the level of the warning. At the high level
// caches go, memory goes back to the system and a dump is written, at most once in each Pause between dumps. At the last level all caches
// go, a dump is written and the process ends as a stop signal ends it. Each level acts once until the heap went under the high level.
// Growth is counted per lookEvery, measured over lookEvery at least, as collections come at any pace
func (d *Diagnostics) look(w *watching, s snapshot, now time.Time, inUse bool) {
	l := d.Levels()
	if inUse {
		s.heap = s.used
	}
	// Growth compares one measure with itself, so a change of measure starts it again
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
		log.Error().Err(err).Msg("The memory watch could not write its dump")
	}
	if level == Last {
		d.quit(s, l, dump)
		return
	}
	log.Warn().Int64("heap", s.heap).Int64("high", l.High).Bool("set", l.Set).Int64("budget", l.Budget).Str("dump", dump.Main()).
		Msg("Memory use reached the memory watch's high level, so caches were cleared and a dump was written")
	d.say("Memory use reached " + strs.Size(float64(s.heap)) + " of live heap, " + l.Reached() + ", so caches were cleared. " +
		dumped(dump))
}

// Warns that the heap grows fast, in the log and to the user
func (d *Diagnostics) growing(s snapshot) {
	log.Warn().Int64("heap", s.heap).Int64("resident", s.resident).Msg("Memory use is growing fast")
	d.say("Memory use is growing fast: " + strs.Size(float64(s.heap)) + " of live heap now. /heapdump writes a memory dump.")
}

// Has every feature let go of its caches, all of them at the last level and the half that is least used at the high one
func (d *Diagnostics) shed(all bool) {
	d.mu.Lock()
	shedders := d.shedders
	d.mu.Unlock()
	for _, shed := range shedders {
		shed(all)
	}
}

// Ends the process at the last level: said in the log and to the user, kept for Close to say, and the process ended as a stop signal
// ends it, its stores closed, rather than have the system kill it
func (d *Diagnostics) quit(s snapshot, l Levels, dump Dump) {
	ended := &Ended{Heap: s.heap, Resident: s.resident, Dump: dump.Main()}
	log.Error().Int64("heap", s.heap).Int64("resident", s.resident).Int64("budget", l.Budget).Str("dump", dump.Main()).
		Msg("icebath is exiting because it neared its memory limit")
	d.say(ended.Error())
	d.mu.Lock()
	d.ended = ended
	end := d.end
	d.mu.Unlock()
	if end != nil {
		end()
	}
}

// Where a dump went, as a sentence
func dumped(dump Dump) string {
	if dump.Main() == "" {
		return "The dump could not be written."
	}
	return "The dump is " + dump.Main() + "."
}
