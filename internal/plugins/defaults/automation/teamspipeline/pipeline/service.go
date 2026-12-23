package pipeline

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Name is the runner service identifier for the Teams pipeline.
const Name = "teams-pipeline"

// look is the recheck delay when jobs are busy or another process owns the lock; RunLimit bounds a single job run.
const (
	look     = time.Minute
	RunLimit = 30 * time.Minute
)

func (p *Pipeline) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Teams meetings"}}
}

func (p *Pipeline) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Teams meetings", About: "Summarizes Microsoft Teams meetings reported by Microsoft Graph",
		Limit: 30 * time.Second, Claims: true}
}

// Start processes due jobs and sleeps until the next retry, schedule shift, wake signal, or shutdown.
func (p *Pipeline) Start(ctx context.Context, _ *runner.Runner) error {
	if p.host != nil {
		p.watched.Do(func() { p.host.Watch(p.stateFiles) })
	}
	for {
		var shifted <-chan struct{}
		if p.host != nil {
			shifted = p.host.Shifted()
		}
		next := p.pass(ctx)
		var timer *time.Timer
		var tick <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(max(time.Until(next), 0))
			tick = timer.C
		}
		select {
		case <-ctx.Done():
		case <-tick:
		case <-p.wake:
		case <-shifted:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// stateFiles returns the state.json path for every profile so writes by another process wake the loop.
func (p *Pipeline) stateFiles() []string {
	names, err := profile.Names(p.config)
	if err != nil {
		return nil
	}
	files := make([]string, 0, len(names))
	for _, name := range names {
		files = append(files, statePath(p.config.In(name)))
	}
	return files
}

// Due returns the number of pending jobs for cfg.
func (p *Pipeline) Due(cfg *config.Config) int {
	state, err := Load(cfg)
	if err != nil {
		return 0
	}
	waiting := 0
	for _, job := range state.Jobs {
		if due(job) {
			waiting++
		}
	}
	return waiting
}

// Wake triggers an immediate check for pending jobs.
func (p *Pipeline) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// runLock returns the per-profile lock file path for executing jobs.
func runLock(cfg *config.Config) string { return filepath.Join(Folder(cfg), "run.lock") }

// due reports whether job is ready to run immediately.
func due(job *Job) bool {
	switch {
	case job.Status == Received, slices.Contains(running, job.Status):
		return true
	case job.Status == Retrying:
		return !job.Next.After(time.Now())
	}
	return false
}

// pass runs due jobs across all profiles and returns the earliest upcoming retry time, or zero if none are scheduled.
func (p *Pipeline) pass(ctx context.Context) (next time.Time) {
	soon := func(at time.Time) {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	names, err := profile.Names(p.config)
	if err != nil {
		return next
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return next
		}
		cfg := p.config.In(name)
		state, err := Load(cfg)
		if err != nil {
			continue
		}
		var jobs []*Job
		for _, job := range state.Sorted() {
			switch {
			case due(job):
				jobs = append(jobs, job)
			case job.Status == Retrying:
				soon(job.Next)
			}
		}
		// Skip unscheduled or paused profiles; Graph subscriptions continue to renew on the owning host so no meetings are missed.
		if p.host != nil && !p.host.Starts(name) || len(jobs) == 0 {
			continue
		}
		release, free, err := fsx.TryLock(runLock(cfg))
		if err != nil || !free {
			// Another process owns the run lock; check again after look.
			soon(time.Now().Add(look))
			continue
		}
		// Re-check after look for any retries scheduled during this pass.
		soon(time.Now().Add(look))
		slices.Reverse(jobs)
		for _, job := range jobs {
			if ctx.Err() != nil || p.host != nil && !p.host.Starts(name) {
				break
			}
			runCtx, cancel := context.WithTimeout(ctx, RunLimit)
			if _, err := p.Run(runCtx, cfg, job.ID, false); err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
				log.Info().Err(err).Str("job", job.ID).Str("profile", name).Msg("Teams meeting job failed")
			}
			cancel()
		}
		release()
	}
	return next
}
