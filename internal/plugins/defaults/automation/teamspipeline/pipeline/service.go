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

// How often the service looks for jobs that are due, and how long one run of a job may take, here or as a person asks for it
const (
	look     = time.Minute
	RunLimit = 30 * time.Minute
)

func (p *Pipeline) Sources() []runner.Source {
	return []runner.Source{{Name: Source, Title: "Teams meetings"}}
}

func (p *Pipeline) Service() runner.Service {
	return runner.Service{Name: Name, Title: "Teams meetings", About: "Summarizes Microsoft Teams meetings Microsoft Graph tells of",
		Limit: 30 * time.Second}
}

// Runs the jobs that are due every minute, and at once when a notification made one, until the context ends; a job it stops is taken up
// again at the next start. The subscriptions are kept by the keeper of Microsoft Graph
func (p *Pipeline) Start(ctx context.Context, _ *runner.Runner) error {
	ticker := time.NewTicker(look)
	defer ticker.Stop()
	for {
		p.pass(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-p.wake:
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

// One pass over the profiles: the jobs that are due run in turn
func (p *Pipeline) pass(ctx context.Context) {
	names, err := profile.Names(p.config)
	if err != nil {
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		cfg := p.config.In(name)
		state, err := Load(cfg)
		if err != nil {
			continue
		}
		var jobs []*Job
		for _, job := range state.Sorted() {
			if due(job) {
				jobs = append(jobs, job)
			}
		}
		// The jobs of a profile a stop of icebath holds wait, kept as they are, until it is lifted; its subscriptions are still looked after by
		// the keeper of Microsoft Graph, so no meeting is missed meanwhile
		if p.host.Held(name) != "" || len(jobs) == 0 {
			continue
		}
		release, free, err := fsx.TryLock(runLock(cfg))
		if err != nil || !free {
			continue
		}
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
}
