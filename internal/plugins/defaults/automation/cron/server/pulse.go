package server

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/clocks"
	cronconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Ends of runs of jobs kept for what follows them, the newest last
const endsKept = 200

// How the scheduler's work went in this process, which monitoring reads
type pulse struct {
	mu sync.Mutex
	// When a tick last began, and when one last read the jobs of every profile without failing
	beat, good time.Time
	// next is when the sleeping scheduler plans its next look, zero while only a wake starts it.
	next time.Time
	// By profile: runs late that were made up, runs late that were skipped as runs missed are not made up, and ticks that could not read
	// the jobs
	caught, late, unread map[string]int
	// By profile: runs an outside clock never fired that this icebath fired once their grace passed
	unfired map[string]int
	// Runs of jobs that ended, the newest last, each numbered
	ends []JobEnd
	seq  int
	// Why a tick last failed to read jobs and when, cleared by a tick that read every profile's. And whether the open files ran out in the
	// tick going on, which lengthens the wait for the next (ticker.go)
	fault     string
	faultAt   time.Time
	exhausted bool
}

// One run of a job that ended, as the scheduler judged it
type JobEnd struct {
	// Number of the end among those of this process, the first 1
	Seq     int
	Profile string
	Job     string
	// ok, error, silent, no_change or stopped
	Status string
	// Why it failed, empty when it did not
	Failure string
	Started time.Time
	Ended   time.Time
}

// How the scheduler's work went in this process, as it stands now
type Pulse struct {
	// When a tick last began, and when one last read the jobs of every profile without failing. Zero before one did
	Beat, Good time.Time
	// Next is when the scheduler plans its next look, zero while only a jobs change wakes it.
	Next time.Time
	// By profile: runs late that were made up, runs late that were skipped, and ticks that could not read the jobs
	Caught, Late, Unread map[string]int
	// By profile: runs an outside clock never fired that this icebath fired once their grace passed
	Unfired map[string]int
	// Runs of jobs that ended lately, the newest last
	Ends []JobEnd
	// Why a tick last failed to read jobs and when, empty once a tick read every profile's
	Fault   string
	FaultAt time.Time
}

// Counts one of a profile in the count, made when missing. Called holding the lock
func bump(counts *map[string]int, profile string) {
	if *counts == nil {
		*counts = map[string]int{}
	}
	(*counts)[profile]++
}

// Notes that a tick began, or that one read the jobs of every profile without failing, which clears the last error of the ticks
func (p *pulse) ticked(good bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if good {
		p.good, p.fault, p.faultAt = time.Now(), "", time.Time{}
		return
	}
	p.beat, p.exhausted = time.Now(), false
}

// planned notes when the next look comes, zero while only a wake starts it.
func (p *pulse) planned(next time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.next = next
}

// Whether the open files ran out in the last tick
func (p *pulse) ranOut() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exhausted
}

// Notes a run of the profile that was late: made up, or skipped
func (p *pulse) lateRun(profile string, caught bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if caught {
		bump(&p.caught, profile)
		return
	}
	bump(&p.late, profile)
}

// Notes a tick that could not read the jobs of the profile, and why, as the last error of the ticks. Whether the open files ran out in it
func (p *pulse) failed(profile string, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	bump(&p.unread, profile)
	p.fault, p.faultAt = err.Error(), time.Now()
	p.exhausted = p.exhausted || clocks.Exhausted(err)
}

// Notes a run of the profile an outside clock never fired that this icebath fired once its grace passed
func (p *pulse) firedHere(profile string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	bump(&p.unfired, profile)
}

// Notes a run of a job that ended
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

// Whether the job's next run is past its time by more than it may be late, so it was not taken when it was due
func (s *Scheduler) Overdue(cfg *config.Config, job *Job) bool {
	// A job a provider's limit holds waits for the hold to end, which is not its clock failing it (outages.go)
	if !job.Runnable() || job.NextRunAt.IsZero() || s.Holding(cfg, job) != nil {
		return false
	}
	return time.Since(job.NextRunAt) > grace(job, cfg.GetDuration(cronconfig.Grace), jobZone(job, zone(cfg)))
}

// Why the folder the profile keeps its jobs in takes no writes, nil when it does or is not made yet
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

// How the scheduler's work went in this process, as it stands now
func (s *Scheduler) Pulse() Pulse {
	p := &s.pulse
	p.mu.Lock()
	defer p.mu.Unlock()
	return Pulse{Beat: p.beat, Good: p.good, Next: p.next, Caught: maps.Clone(p.caught), Late: maps.Clone(p.late), Unread: maps.Clone(p.unread),
		Unfired: maps.Clone(p.unfired), Ends: slices.Clone(p.ends), Fault: p.fault, FaultAt: p.faultAt}
}
