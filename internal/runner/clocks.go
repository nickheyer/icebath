package runner

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Clock controls when a profile's scheduled jobs fire, either via the built-in scheduler or an external trigger service.
type Clock struct {
	// Name is the lowercase identifier used in the scheduler setting.
	Name, Title, About string
	// Inside marks the built-in process clock, which runs on its own tick with nil Run and no catch-up.
	Inside bool
	// Lacks returns a user-facing sentence explaining why the clock cannot run for cfg right now, or empty if ready. Must not block.
	Lacks func(cfg *config.Config) string
	// Run drives job firing for cfg through fires until ctx is canceled. Returning an error falls back to the built-in clock until restarted.
	Run func(ctx context.Context, cfg *config.Config, fires Fires) error
	// Changed notifies an external clock when profile jobs are created, updated, paused, or removed. Nil if unused.
	Changed func(ctx context.Context, cfg *config.Config, jobs []Job) error
	// Register validates or registers a job trigger before saving. Returning an error rejects the save. Nil if unused.
	Register func(ctx context.Context, cfg *config.Config, job Job) error
	// Recover closes unfinished fires left by an exited process and returns the count closed. Nil if unused.
	Recover func(ctx context.Context, cfg *config.Config) (int, error)
}

// Fires lets a Clock inspect due jobs, claim occurrences across icebath processes, and dispatch them.
type Fires interface {
	// Due returns the profile's jobs along with their next scheduled run time.
	Due(ctx context.Context) ([]Job, error)
	// Claim claims an occurrence of the job ID (due now, any time if manual, or forced even if paused, which resumes it). Returns nil
	// without error if already claimed, already fired, completed, or not yet due.
	Claim(ctx context.Context, job string, force, manual bool) (*Claim, error)
	// Fire runs a claimed occurrence through the scheduler in the background and releases the claim when finished.
	Fire(ctx context.Context, claim *Claim) error
}

// Claim represents a claimed job occurrence.
type Claim struct {
	Job Job
	// At is the scheduled occurrence time, or zero for manual runs.
	At time.Time
	// By uniquely identifies the process and claim holder.
	By string
}

// Clocker is implemented by registrants that provide scheduling clocks.
type Clocker interface {
	Clocks(cfg *config.Config) []Clock
}

// Clocks returns all clocks available for cfg in registration order, including nested registries.
func (r *Registry) Clocks(cfg *config.Config) []Clock {
	var out []Clock
	for _, registrant := range r.all() {
		if clocker, ok := registrant.(Clocker); ok {
			out = append(out, clocker.Clocks(cfg)...)
		}
	}
	return out
}
