// Package diagnostics manages CPU profiles, memory dumps, and the memory monitor that warns on rapid growth, clears caches at the high
// threshold, and dumps and exits cleanly before an OS OOM kill. It also holds the shutdown and liveness watchdogs with their forensics,
// and the host memory and disk readouts with the verdict on how the previous server life ended.
package diagnostics

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	diagnosticsconfig "github.com/lotekrelay/icebath/v2/internal/diagnostics/config"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Exit code used when the process shuts itself down for low memory (matches SIGKILL/OOM so service managers restart it).
const memoryExit = 137

// ReasonMemory is the exit reason recorded when the memory monitor shuts down the process.
const ReasonMemory = "memory"

// hostEvery is how often host memory pressure, OOM kill counts, and liveness timestamps are recorded.
const hostEvery = 30 * time.Second

// hostSample stores one host memory pressure and OOM kill snapshot.
type hostSample struct {
	pressure    string
	group, host int64
	cgroup      uint64
	// Own resident memory, host total and available memory, and swap in use, in bytes (0 when unread)
	resident, total, available, swap int64
	at                               time.Time
}

// hostNow captures current host memory, pressure, and OOM kill counts.
func hostNow(now time.Time) hostSample {
	group, host, _ := proc.OOMKills()
	cgroup, _ := proc.OOMGroup()
	memory, read := proc.ReadMemory()
	sample := hostSample{pressure: monitoring.Pressure(memory, read), group: group, host: host, cgroup: cgroup,
		resident: max(proc.ReadSelf().Resident, 0), at: now}
	if read {
		sample.total, sample.available, sample.swap = max(memory.Total, 0), max(memory.Available, 0), max(memory.Swap, 0)
	}
	return sample
}

// into copies the host sample into a process record.
func (h hostSample) into(p *running.Process) {
	p.Pressure, p.OOMGroup, p.OOMHost, p.Cgroup, p.Sampled = h.pressure, h.group, h.host, h.cgroup, h.at
	p.Resident, p.Total, p.Available, p.Swap = h.resident, h.total, h.available, h.swap
}

// memSample records one post-warmup heap and resident memory observation.
type memSample struct {
	at       time.Time
	heap     int64
	resident int64
}

// Diagnostics manages CPU profiling, memory dumps, and the memory monitor for this process.
type Diagnostics struct {
	config *config.Config
	// Process start timestamp.
	started time.Time

	mu sync.Mutex
	// Post-warmup memory samples used to measure sustained growth.
	samples []memSample
	// Cache-shedding callbacks invoked at the high threshold (partial) and final threshold (all).
	shedders []func(all bool)
	// Shutdown and user notification callbacks, nil until wired by main.
	end  func()
	tell func(profile, text string)
	// The background work that Start, Activate and Guarding begin ends with ctx, which stop cancels, and done counts it so Close waits
	// for it. Both ctx and stop are nil until one of those calls starts something.
	ctx  context.Context
	stop context.CancelFunc
	done sync.WaitGroup
	// Set once Close began, after which spawn refuses work
	closed bool
	// Set once Activate started the service manager checks, and once Guarding started the liveness watchdog
	activated, guarded bool
	// Shutdown details when the monitor stops the process, nil otherwise.
	ended *Ended
	// Most recent dump written by this process, zero if none.
	newest Dump
	// Process record, nil until wired by main.
	self *running.Self
	// Timestamp of the last host sample written by the watch goroutine.
	hosted time.Time
	// Verdict on how the previous server life ended, judged at Start.
	prior Prior
	// Shutdown watchdog armed when shutdown began, nil until then.
	watchdog *watchdog
	// Process exit status callback used by the shutdown watchdog on a wedged stop, nil until wired by main.
	exits func() int
	// Liveness watchdog hand-overs and decision, with a lock of its own so a firing watchdog never waits on mu.
	live liveness
	// Continuous CPU profile from settings, nil when none records
	cpu *cpuProfile
	// Held while an on-demand CPU profile records
	profiling sync.Mutex
	// Held while a memory dump is written, so two dumps never collect and write at once
	dumping sync.Mutex
	// launchd's live exit timeout for this process's job, read by Activate, or zero before that, when launchd does not run it or it could
	// not be read
	launchd time.Duration
}

// Ended is the error returned by Close when the memory monitor shuts down the process.
type Ended struct {
	// Live heap and resident memory at shutdown, plus the dump path if written.
	Heap, Resident int64
	Dump           string
}

func (e *Ended) Error() string {
	return fmt.Sprintf("icebath exited because it approached its memory limit: %s live heap, %s resident. Dump: %s.",
		strs.Size(float64(e.Heap)), strs.Size(float64(e.Resident)), cmp.Or(e.Dump, "unavailable (write failed)"))
}

// ExitCode returns the OOM-equivalent exit code.
func (e *Ended) ExitCode() int {
	return memoryExit
}

func New(cfg *config.Config) *Diagnostics {
	diagnosticsconfig.Register(cfg)
	return &Diagnostics{config: cfg, started: time.Now()}
}

// Shedding registers a callback to release caches when memory approaches the limit.
func (d *Diagnostics) Shedding(shed func(all bool)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shedders = append(d.shedders, shed)
}

// Ending registers the shutdown callback invoked at the final memory threshold after recording the memory exit.
func (d *Diagnostics) Ending(end func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if end == nil {
		d.end = nil
		return
	}
	d.end = func() {
		d.Exiting(memoryExit, ReasonMemory)
		end()
	}
}

// Exiting writes the exit code, reason, and current host memory metrics to the process record.
func (d *Diagnostics) Exiting(code int, reason string) {
	d.mu.Lock()
	self := d.self
	d.mu.Unlock()
	now := time.Now()
	sample := hostNow(now)
	self.Update(func(p *running.Process) {
		sample.into(p)
		p.ExitCode, p.ExitReason, p.Exited = code, reason, now
	})
}

// Running sets the process record used to store host memory metrics and exit status.
func (d *Diagnostics) Running(self *running.Self) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.self = self
}

// Telling sets the callback used to send memory warnings to active sessions.
func (d *Diagnostics) Telling(tell func(profile, text string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tell = tell
}

// Start launches configured CPU profiling, startup memory dumps, and the memory monitor. A Start after Close starts nothing.
func (d *Diagnostics) Start() {
	d.mu.Lock()
	closed := d.closed
	d.mu.Unlock()
	if closed {
		return
	}
	d.judge()
	if asked := strings.TrimSpace(d.config.GetString(diagnosticsconfig.CPUProfile)); asked != "" {
		path, moved := d.profilePath(asked)
		if moved {
			log.Warn().Str("asked", asked).Str("file", path).Msg("The CPU profile setting names a file outside the logs folder, so the " +
				"profile is written to the profiles folder instead")
		}
		if cpu, err := startProfile(path); err != nil {
			log.Warn().Str("file", path).Err(err).Msg("Failed to start CPU profile")
		} else {
			d.mu.Lock()
			d.cpu = cpu
			d.mu.Unlock()
			if !d.spawn(func(ctx context.Context) { d.recordCPU(ctx, cpu) }) {
				// Close came first, so the profile ends at once and still writes what it recorded.
				ended, end := context.WithCancel(context.Background())
				end()
				d.recordCPU(ended, cpu)
			}
		}
	}
	if d.config.GetBool(diagnosticsconfig.DumpAtStart) {
		d.spawn(func(context.Context) {
			if dump, err := d.Dump(Manual); err != nil {
				log.Warn().Err(err).Msg("Failed to write startup memory dump")
			} else {
				log.Info().Str("dump", dump.Main()).Msg("Wrote startup memory dump")
			}
		})
	}
	d.spawn(func(ctx context.Context) {
		d.sampleHost(time.Now())
		d.watch(ctx)
	})
}

// recordCPU records the continuous CPU profile from settings until ctx ends.
func (d *Diagnostics) recordCPU(ctx context.Context, cpu *cpuProfile) {
	cpu.run(ctx)
	d.mu.Lock()
	d.cpu = nil
	d.mu.Unlock()
}

// Activate starts, once, the service manager checks that a stop relies on when it drains runs: it warns when the systemd unit running
// this process allows a stop less time than it needs, and reads the launchd job's live exit timeout, which bounds the run drain and the
// shutdown watchdog when a signal began the stop. Repeated calls do nothing, and so does a call after Close.
func (d *Diagnostics) Activate() {
	d.mu.Lock()
	activated := d.activated
	d.activated = true
	d.mu.Unlock()
	if activated {
		return
	}
	d.aligned()
	d.exitTimed()
}

// spawn runs work in the background with the context Close cancels, and Close waits for it. It reports false, and runs nothing, once
// Close began.
func (d *Diagnostics) spawn(work func(ctx context.Context)) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return false
	}
	if d.ctx == nil {
		d.ctx, d.stop = context.WithCancel(context.Background())
	}
	ctx := d.ctx
	d.done.Go(func() { work(ctx) })
	return true
}

// Close stops CPU profiling, the memory monitor, the service manager checks and the liveness watchdog, and waits for them, returning
// *Ended if the monitor triggered shutdown. Close works whether or not Start, Activate or Guarding ran.
func (d *Diagnostics) Close() error {
	d.mu.Lock()
	d.closed = true
	stop, ended := d.stop, d.ended
	d.mu.Unlock()
	if stop != nil {
		stop()
	}
	d.done.Wait()
	if ended != nil {
		return ended
	}
	return nil
}

// Folder returns the configured directory for memory dumps.
func (d *Diagnostics) Folder() string {
	return d.config.GetPath(diagnosticsconfig.DumpFolder)
}

// recordSample updates the host record at most once per hostEvery and appends a post-warmup memory sample at most once per sampleEvery,
// capped at maxSamples.
func (d *Diagnostics) recordSample(now time.Time, s snapshot) {
	d.sampleHost(now)
	if now.Sub(d.started) < growthWarmup || s.resident <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if n := len(d.samples); n > 0 && now.Sub(d.samples[n-1].at) < sampleEvery {
		return
	}
	d.samples = append(d.samples, memSample{at: now, heap: s.heap, resident: s.resident})
	if len(d.samples) > maxSamples {
		copy(d.samples, d.samples[len(d.samples)-maxSamples:])
		d.samples = d.samples[:maxSamples]
	}
}

// sampleHost writes host memory pressure, OOM kill counts, and a timestamp to the process record at most once per hostEvery.
func (d *Diagnostics) sampleHost(now time.Time) {
	d.mu.Lock()
	self := d.self
	d.mu.Unlock()
	if self == nil || !d.hosted.IsZero() && now.Sub(d.hosted) < hostEvery && !now.Before(d.hosted) {
		return
	}
	d.hosted = now
	sample := hostNow(now)
	if err := self.Update(sample.into); err != nil {
		log.Debug().Err(err).Msg("Failed to write host memory pressure to process record")
	}
}

// say sends a process-wide notice to active sessions.
func (d *Diagnostics) say(text string) {
	d.mu.Lock()
	tell := d.tell
	d.mu.Unlock()
	if tell != nil {
		tell("", text)
	}
}
