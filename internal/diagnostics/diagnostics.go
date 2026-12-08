// Package diagnostics keeps what shows why icebath is slow or large: the profile of the processor time each process writes as it runs, the
// memory dumps, and the memory watch that warns as the memory grows fast, lets go of caches and dumps at its high level, and at its last
// one dumps and ends the process cleanly rather than have the system kill it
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
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Status a process that ended itself for lack of memory exits with, the one a kill by the system leaves, so a service manager restarts it
const memoryExit = 137

// memSample records one post-warmup heap and resident memory observation.
type memSample struct {
	at       time.Time
	heap     int64
	resident int64
}

// The diagnostics of this process
type Diagnostics struct {
	config *config.Config
	// When the process started, as the host was made
	started time.Time

	mu sync.Mutex
	// Post-warmup memory samples used to measure sustained growth
	samples []memSample
	// What lets go of caches at the high level, each a feature's, all of them at the last level
	shedders []func(all bool)
	// Ends the process as a stop signal ends it, and tells the user on a profile something once. nil until main hands them over
	end  func()
	tell func(profile, text string)
	// Stops the profile and the watch, and waits for them
	stop context.CancelFunc
	done sync.WaitGroup
	// Why the watch ended the process, nil while it did not
	ended *Ended
	// The newest dump this process wrote, zero for none
	newest Dump
}

// The process ended itself for lack of memory, which Close says so the process exits with the status a kill by the system leaves
type Ended struct {
	// Live heap and resident memory as it ended, and the dump written then
	Heap, Resident int64
	Dump           string
}

func (e *Ended) Error() string {
	return fmt.Sprintf("icebath exited because it neared its memory limit: %s live heap, %s resident. The dump is %s.",
		strs.Size(float64(e.Heap)), strs.Size(float64(e.Resident)), cmp.Or(e.Dump, "missing because it could not be written"))
}

// Status the process exits with
func (e *Ended) ExitCode() int {
	return memoryExit
}

func New(cfg *config.Config) *Diagnostics {
	diagnosticsconfig.Register(cfg)
	return &Diagnostics{config: cfg, started: time.Now()}
}

// Takes what lets go of a feature's caches when the memory nears what the process may use, all of them at the last level
func (d *Diagnostics) Shedding(shed func(all bool)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shedders = append(d.shedders, shed)
}

// Takes what ends the process as a stop signal ends it, which the watch calls at its last level
func (d *Diagnostics) Ending(end func()) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.end = end
}

// Takes how the user is told what the watch found, in the sessions of the profile of the process
func (d *Diagnostics) Telling(tell func(profile, text string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tell = tell
}

// Starts what the settings ask once the process is set up: the profile of its processor time, the dump at start, and the memory watch,
// which reads Memory watch at every look so turning it off or on holds at once
func (d *Diagnostics) Start() {
	ctx, stop := context.WithCancel(context.Background())
	d.mu.Lock()
	d.stop = stop
	d.mu.Unlock()
	if path := strings.TrimSpace(d.config.GetString(diagnosticsconfig.CPUProfile)); path != "" {
		if cpu, err := startProfile(fsx.ExpandHome(path)); err != nil {
			log.Warn().Str("file", path).Err(err).Msg("The CPU profile could not be started")
		} else {
			d.done.Go(func() { cpu.run(ctx) })
		}
	}
	if d.config.GetBool(diagnosticsconfig.DumpAtStart) {
		d.done.Go(func() {
			if dump, err := d.Dump(Manual); err != nil {
				log.Warn().Err(err).Msg("The memory dump at start could not be written")
			} else {
				log.Info().Str("dump", dump.Main()).Msg("A memory dump was written as icebath started")
			}
		})
	}
	d.done.Go(func() { d.watch(ctx) })
}

// Stops the profile, writing it whole a last time, and the watch. The process ended itself for lack of memory when it says so, as an
// *Ended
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

// Folder the dumps go to, as Dump folder names it
func (d *Diagnostics) Folder() string {
	return d.config.GetPath(diagnosticsconfig.DumpFolder)
}

// recordSample appends a post-warmup memory sample at most once per sampleEvery, retaining at most maxSamples entries.
func (d *Diagnostics) recordSample(now time.Time, s snapshot) {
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

// Shows a notice about the whole process, such as low memory, on every profile
func (d *Diagnostics) say(text string) {
	d.mu.Lock()
	tell := d.tell
	d.mu.Unlock()
	if tell != nil {
		tell("", text)
	}
}
