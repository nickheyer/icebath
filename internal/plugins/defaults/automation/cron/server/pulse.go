package server

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// endsKept is the maximum number of completed job run records retained in memory.
const endsKept = 200

// pulse tracks in-process scheduler metrics and recent job outcomes for monitoring.
type pulse struct {
	mu sync.Mutex
	// beat and good record when the last tick started and when all profiles were last read without error.
	beat, good time.Time
	// next is the scheduled time of the next check, or zero when waiting solely for a wake signal.
	next time.Time
	// Per-profile counters for caught-up late runs, skipped late runs, and failed job reads.
	caught, late, unread map[string]int
	// unfired counts runs per profile that an external clock missed past grace and this process fired.
	unfired map[string]int
	// ends stores recent completed job runs in chronological order.
	ends []JobEnd
	seq  int
	// fault and faultAt record the most recent tick read failure until cleared, and exhausted tracks file-descriptor exhaustion for backoff.
	fault     string
	faultAt   time.Time
	exhausted bool
}

// JobEnd records the outcome of a completed job run.
type JobEnd struct {
	// Seq is the 1-based sequence number of this run completion in the current process.
	Seq     int
	Profile string
	Job     string
	// ok, error, silent, no_change, or stopped.
	Status string
	// Failure is the error message if the run failed, or empty.
	Failure string
	Started time.Time
	Ended   time.Time
}

// Pulse is a snapshot of scheduler activity and recent job outcomes in this process.
type Pulse struct {
	// Beat and Good record the last tick start and last fully successful read across all profiles.
	Beat, Good time.Time
	// Next is when the scheduler plans its next check, or zero when waiting solely for a wake signal.
	Next time.Time
	// Caught, Late, and Unread count caught-up runs, skipped late runs, and failed reads per profile.
	Caught, Late, Unread map[string]int
	// Unfired counts runs per profile that an external clock missed past grace and this process fired.
	Unfired map[string]int
	// Ends lists recent completed job runs in chronological order.
	Ends []JobEnd
	// Fault and FaultAt record the last tick read error and timestamp until cleared by a successful tick.
	Fault   string
	FaultAt time.Time
}

// bump increments counts[profile], initializing the map if nil. Caller must hold p.mu.
func bump(counts *map[string]int, profile string) {
	if *counts == nil {
		*counts = map[string]int{}
	}
	(*counts)[profile]++
}

// ticked records a tick start (good=false) or a successful read across all profiles (good=true), clearing any prior fault.
func (p *pulse) ticked(good bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if good {
		p.good, p.fault, p.faultAt = time.Now(), "", time.Time{}
		return
	}
	p.beat, p.exhausted = time.Now(), false
}

// planned records the scheduled time of the next check, or zero when waiting solely for a wake signal.
func (p *pulse) planned(next time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = next
}

// ranOut reports whether the last tick encountered file-descriptor exhaustion.
func (p *pulse) ranOut() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exhausted
}

// lateRun increments the caught-up or skipped late-run counter for profile.
func (p *pulse) lateRun(profile string, caught bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if caught {
		bump(&p.caught, profile)
		return
	}
	bump(&p.late, profile)
}

// caughtUp sets the profile's caught-up late run count to total, the count kept with its job store across restarts.
func (p *pulse) caughtUp(profile string, total int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.caught == nil {
		p.caught = map[string]int{}
	}
	p.caught[profile] = max(total, p.caught[profile])
}

// failed records a tick read error for profile and updates file-descriptor exhaustion status.
func (p *pulse) failed(profile string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	bump(&p.unread, profile)
	p.fault, p.faultAt = err.Error(), time.Now()
	p.exhausted = p.exhausted || clocks.Exhausted(err)
}

// firedHere increments the counter for runs fired locally after an external clock missed grace.
func (p *pulse) firedHere(profile string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	bump(&p.unfired, profile)
}

// ended appends a completed job run to the bounded history.
func (p *pulse) ended(end JobEnd) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.seq++
	end.Seq = p.seq
	p.ends = append(p.ends, end)
	if over := len(p.ends) - endsKept; over > 0 {
		p.ends = slices.Clone(p.ends[over:])
	}
}

// Overdue reports whether job's NextRunAt is past its grace period and not delayed by a provider rate-limit delay.
func (s *Scheduler) Overdue(cfg *config.Config, job *Job) bool {
	// Skip jobs waiting on an active provider delay.
	if !job.Runnable() || job.NextRunAt.IsZero() || s.Holding(cfg, job) != nil {
		return false
	}
	return time.Since(job.NextRunAt) > grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, zone(cfg)))
}

// Writable checks whether the profile's cron directory is writable, returning nil if it does not exist yet.
func (s *Scheduler) Writable(cfg *config.Config) error {
	dir := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cron")
	if !fsx.IsDir(dir) {
		return nil
	}
	probe, err := os.CreateTemp(dir, ".writable-*")
	if err != nil {
		return err
	}
	probe.Close()
	os.Remove(probe.Name())
	return nil
}

// Pulse returns a consistent snapshot of the scheduler's current state.
func (s *Scheduler) Pulse() Pulse {
	p := &s.pulse
	p.mu.Lock()
	defer p.mu.Unlock()
	return Pulse{Beat: p.beat, Good: p.good, Next: p.next, Caught: maps.Clone(p.caught), Late: maps.Clone(p.late), Unread: maps.Clone(p.unread),
		Unfired: maps.Clone(p.unfired), Ends: slices.Clone(p.ends), Fault: p.fault, FaultAt: p.faultAt}
}
