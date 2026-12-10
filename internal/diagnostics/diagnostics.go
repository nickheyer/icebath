// Package diagnostics manages CPU profiles, memory dumps, and the memory monitor that warns on rapid growth, clears caches at the high
// threshold, and dumps and exits cleanly before an OS OOM kill.
package diagnostics

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	diagnosticsconfig "github.com/nickheyer/icebath/v2/internal/diagnostics/config"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	at          time.Time
}

// hostNow captures current host memory pressure and OOM kill counts.
func hostNow(now time.Time) hostSample {
	group, host, _ := proc.OOMKills()
	cgroup, _ := proc.OOMGroup()
	return hostSample{pressure: monitoring.Pressure(proc.ReadMemory()), group: group, host: host, cgroup: cgroup, at: now}
}

// into copies the host sample into a process record.
func (h hostSample) into(p *running.Process) {
	p.Pressure, p.OOMGroup, p.OOMHost, p.Cgroup, p.Sampled = h.pressure, h.group, h.host, h.cgroup, h.at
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
	// Cancels background profiling and monitoring, and waits for completion.
	stop context.CancelFunc
	done sync.WaitGroup
	// Shutdown details when the monitor stops the process, nil otherwise.
	ended *Ended
	// Most recent dump written by this process, zero if none.
	newest Dump
	// Process record, nil until wired by main.
	self *running.Self
	// Timestamp of the last host sample written by the watch goroutine.
	hosted time.Time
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

// Start launches configured CPU profiling, startup memory dumps, and the memory monitor.
func (d *Diagnostics) Start() {
	ctx, stop := context.WithCancel(context.Background())
	d.mu.Lock()
	d.stop = stop
	d.mu.Unlock()
	if path := strings.TrimSpace(d.config.GetString(diagnosticsconfig.CPUProfile)); path != "" {
		if cpu, err := startProfile(fsx.ExpandHome(path)); err != nil {
			log.Warn().Str("file", path).Err(err).Msg("Failed to start CPU profile")
		} else {
			d.done.Go(func() { cpu.run(ctx) })
		}
	}
	if d.config.GetBool(diagnosticsconfig.DumpAtStart) {
		d.done.Go(func() {
			if dump, err := d.Dump(Manual); err != nil {
				log.Warn().Err(err).Msg("Failed to write startup memory dump")
			} else {
				log.Info().Str("dump", dump.Main()).Msg("Wrote startup memory dump")
			}
		})
	}
	d.done.Go(func() {
		d.sampleHost(time.Now())
		d.watch(ctx)
	})
}

// Close stops CPU profiling and the memory monitor, returning *Ended if the monitor triggered shutdown.
func (d *Diagnostics) Close() error {
	d.mu.Lock()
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
