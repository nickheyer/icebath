package pipeline

import (
	"context"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Name of the service
const Name = "teams-pipeline"

// How soon the service looks again after jobs ran or another icebath holds them, and how long one run of a job may take
const (
	look     = time.Minute
	RunLimit = 30 * time.Minute
)

func (p *Pipeline) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Teams meetings"}}
}

func (p *Pipeline) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Teams meetings", About: "Summarizes Microsoft Teams meetings reported by Microsoft Graph",
		Limit: 30 * time.Second}
}

// Start runs the due jobs, then sleeps until a retry comes due or a notification or a lifted stop wakes it. With no job waiting it sets no
// timer. A job it stops is taken up again at the next start, and the keeper of Microsoft Graph keeps the subscriptions.
func (p *Pipeline) Start(ctx context.Context, _ *runner.Runner) error {
	for {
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
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
}

// How many jobs of the profile are due now: those a stop of icebath holds while it is in force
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

// Has the service look at the jobs at once, such as when a stop of icebath that held them is lifted
func (p *Pipeline) Wake() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// File the icebath that runs the jobs of a profile holds while it does
func runLock(cfg *config.Config) string { return filepath.Join(Folder(cfg), "run.lock") }

// Whether the job is due now: received, stopped midway by a stop of icebath, or waiting for a retry whose time came
func due(job *Job) bool {
	switch {
	case job.Status == Received, slices.Contains(running, job.Status):
		return true
	case job.Status == Retrying:
		return !job.Next.After(time.Now())
	}
	return false
}

// pass runs the due jobs of every profile in turn. It returns when the next pass is due, zero when no job waits for a time.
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
		// The jobs of a profile a stop of icebath holds wait, kept as they are, until it is lifted. Its subscriptions are still looked
		// after by the keeper of Microsoft Graph, so no meeting is missed meanwhile. The lift wakes the service
		if p.host.Held(name) != "" || len(jobs) == 0 {
			continue
		}
		release, free, err := fsx.TryLock(runLock(cfg))
		if err != nil || !free {
			// Another icebath runs them, and a look in a while takes them over should it end
			soon(time.Now().Add(look))
			continue
		}
		// What the runs leave for later is read at the next pass
		soon(time.Now().Add(look))
		slices.Reverse(jobs)
		for _, job := range jobs {
			if ctx.Err() != nil {
				break
			}
			runCtx, cancel := context.WithTimeout(ctx, RunLimit)
			if _, err := p.Run(runCtx, cfg, job.ID, false); err != nil && ctx.Err() == nil {
				log.Info().Err(err).Str("job", job.ID).Str("profile", name).Msg("A Teams meeting was not summarized this time")
			}
			cancel()
		}
		release()
	}
	return next
}
