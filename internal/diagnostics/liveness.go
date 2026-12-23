package diagnostics

import (
	"context"
	"os"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ReasonLiveness is the exit reason recorded when the liveness watchdog ends a server that stopped answering.
const ReasonLiveness = "liveness_watchdog"

// Answers reports whether this process serves its address now and, when it does, whether it answered its own liveness probe before ctx
// ended.
type Answers func(ctx context.Context) (serving, answered bool)

// liveness holds the liveness watchdog's hand-overs and its commit-or-stand-down decision.
type liveness struct {
	// Guards every field: held only to read or flip them, never across a probe or any I/O
	mu      sync.Mutex
	answers Answers
	kill    func()
	// The process began to stop, so the shutdown watchdog governs it from here
	stood bool
}

// Guarding gives the liveness watchdog its probe and the function that ends child commands and flushes logs before a forced exit, and
// starts the watchdog once, unless the process began to stop. Until it is called, the watchdog does not run. Close ends the watchdog and
// waits for it.
func (d *Diagnostics) Guarding(answers Answers, kill func()) {
	d.live.mu.Lock()
	d.live.answers, d.live.kill = answers, kill
	stood := d.live.stood
	d.live.mu.Unlock()
	d.mu.Lock()
	again := d.guarded
	d.guarded = true
	d.mu.Unlock()
	if !again && !stood {
		d.spawn(d.guard)
	}
}

// standDown stops the liveness watchdog for good once the process begins to stop. A watchdog already past its decision goes on to end
// the process, since a stop could not finish on a server that stopped answering either.
func (d *Diagnostics) standDown() {
	d.live.mu.Lock()
	defer d.live.mu.Unlock()
	d.live.stood = true
}

// commit decides whether a firing watchdog ends the process: false when the process began to stop first.
func (d *Diagnostics) commit() bool {
	d.live.mu.Lock()
	defer d.live.mu.Unlock()
	return !d.live.stood
}

// livenessPlan is the liveness watchdog's settings as read for one check.
type livenessPlan struct {
	on             bool
	every, timeout time.Duration
	strikes        int
}

// plan reads the liveness watchdog's settings.
func (d *Diagnostics) plan() livenessPlan {
	return livenessPlan{on: d.config.GetBool(diagnosticsconfig.Liveness), every: max(d.config.GetDuration(diagnosticsconfig.LivenessEvery),
		time.Second), timeout: max(d.config.GetDuration(diagnosticsconfig.LivenessTimeout), time.Second),
		strikes: max(d.config.GetInt(diagnosticsconfig.LivenessStrikes), 1)}
}

// guard runs the liveness watchdog until ctx ends: at each interval it asks whether the server answers its own liveness probe, and after
// the set number of missed answers in a row it ends the process with launch.RestartExit, so the service manager starts a fresh one
// instead of keeping a server alive that serves nobody. A process that does not serve its address yet, or any more, is not checked: the
// startup watchdog covers a start and the shutdown watchdog a stop.
func (d *Diagnostics) guard(ctx context.Context) {
	plan := d.plan()
	timer := time.NewTimer(plan.every)
	defer timer.Stop()
	missed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		plan = d.plan()
		d.live.mu.Lock()
		answers, stood := d.live.answers, d.live.stood
		d.live.mu.Unlock()
		switch {
		case stood:
			return
		case !plan.on || answers == nil:
			missed = 0
		default:
			asked, cancel := context.WithTimeout(ctx, plan.timeout)
			serving, answered := answers(asked)
			cancel()
			if ctx.Err() != nil {
				return
			}
			if !serving || answered {
				missed = 0
				break
			}
			missed++
			log.Warn().Int("missed", missed).Int("most", plan.strikes).Str("waited", strs.Rounded(plan.timeout)).
				Msg("The server did not answer its liveness check in time")
			if missed >= plan.strikes && d.unresponsive(missed, plan) {
				return
			}
		}
		timer.Reset(plan.every)
	}
}

// unresponsive records forensics and ends a server that missed strikes liveness checks in a row: a memory sample, a warning when host
// memory is critical, a dump of every goroutine to the logs folder and to standard error, the exit reason and host pressure in the process
// record, child commands ended, and the process record released, all bounded by fireBound. It returns false, and the process runs on,
// when a stop began before the watchdog committed, since the shutdown watchdog governs a stop.
func (d *Diagnostics) unresponsive(strikes int, plan livenessPlan) bool {
	escort := time.AfterFunc(fireBound, func() {
		// A worker that stalled still ends the process, unless a stop won the decision.
		if d.commit() {
			proc.Exit(launch.RestartExit)
		}
	})
	defer escort.Stop()
	log.Error().Int("missed", strikes).Int("exit_code", launch.RestartExit).Msg("The server missed its liveness check several times in " +
		"a row, so icebath is dumping goroutine stacks and exiting for its service manager to restart it.")
	record := fired{Event: "liveness_watchdog_fired", PID: os.Getpid(), Delay: (plan.timeout * time.Duration(strikes)).Seconds(),
		At: isoformat(time.Now()), Strikes: strikes, Every: plan.every.Seconds()}
	if m, ok := d.sampled(); ok {
		record.Memory, record.Pressure = &m, m.Pressure
		starved(m)
	}
	path := d.dumped(record)
	if !d.commit() {
		log.Info().Msg("The liveness watchdog stood down because shutdown began")
		return false
	}
	log.Error().Str("dump", path).Msg("Liveness watchdog fired, forcing process exit")
	d.live.mu.Lock()
	kill := d.live.kill
	d.live.mu.Unlock()
	if kill != nil {
		kill()
	}
	d.Exiting(launch.RestartExit, ReasonLiveness)
	d.release()
	proc.Exit(launch.RestartExit)
	return true
}

// starved warns when host memory is critical as the liveness watchdog fires: a restart frees only this process's memory, so if other
// programs hold the rest the next server will be starved the same way. Its resident memory is named because it may be the one using it.
func starved(m Memory) {
	if m.Pressure != monitoring.PressureCritical {
		return
	}
	event := log.Error().Str("available", known(m.Available)).Str("total", known(m.Total)).Str("resident", known(m.Resident))
	if m.MemoryStall != nil {
		event = event.Float64("memory_full_stall_avg10", m.MemoryStall.FullAvg10)
	}
	event.Msg("Host memory is critically low as the liveness watchdog ends the server. A restart frees only icebath's own memory, so if " +
		"other programs hold the rest, the next server will be starved the same way.")
}

// known formats n bytes, or says it is unknown when negative.
func known(n int64) string {
	if n < 0 {
		return "unknown"
	}
	return strs.Size(float64(n))
}
