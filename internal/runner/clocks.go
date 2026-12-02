package runner

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
)

// What decides when the jobs of a profile fire: the clock of the scheduler of jobs in this process, or a scheduler outside icebath a plugin
// brings, such as a service of triggers an extension speaks to. The scheduler's setting picks one for each profile
type Clock struct {
	// As the scheduler's setting names it, lower case
	Name, Title, About string
	// It is the scheduler's own clock in this process, which its tick runs: Run is nil, and no catching up follows it
	Inside bool
	// Why it can't decide for the profile of the settings now, a sentence a person reads; empty when it can. Read quickly, waiting on nothing
	Lacks func(cfg *config.Config) string
	// Decides for the profile of the settings until ctx ends, firing its jobs through fires as they come due by its reckoning. Returning is
	// it failing, after which the scheduler's own clock decides for the profile until this one is started again
	Run func(ctx context.Context, cfg *config.Config, fires Fires) error
	// Told the jobs of the profile changed, one made, changed, paused or removed, for a clock that keeps them elsewhere; nil for one that
	// keeps nothing of them
	Changed func(ctx context.Context, cfg *config.Config, jobs []Job) error
	// Told a job is about to be saved, for a clock that keeps a trigger of its own for each job: an error refuses the save in its words; nil
	// for one that keeps none
	Register func(ctx context.Context, cfg *config.Config, job Job) error
	// Closes what fires of a process that ended left half done, answering how many it closed; nil for one that keeps none
	Recover func(ctx context.Context, cfg *config.Config) (int, error)
}

// What a clock fires the jobs of a profile through, the scheduler of jobs: each fire claimed once among every icebath of the settings
// folder, so no two run one occurrence of a job
type Fires interface {
	// Jobs of the profile, with when each runs next
	Due(ctx context.Context) ([]Job, error)
	// Claims a fire of the job of the id: the occurrence due now, any time when manual, and one of a paused job too when forced, which
	// resumes it; a fire a minute or more before its time fires off its time. Nil with no error when another claim holds it, its occurrence
	// fired already, the job is done or it is not due
	Claim(ctx context.Context, job string, force, manual bool) (*Claim, error)
	// Runs a claimed fire through the scheduler's run and delivery, in the background; its claim lets go once the run ended
	Fire(ctx context.Context, claim *Claim) error
}

// A fire of a job a clock claimed
type Claim struct {
	Job Job
	// Occurrence of the schedule it fires, zero for one fired by hand
	At time.Time
	// What holds it, unique to the process and the claim
	By string
}

// Registrant that brings clocks that decide when jobs fire, the scheduler's own and those of plugins, such as the schedulers of the
// extensions of a profile
type Clocker interface {
	Clocks(cfg *config.Config) []Clock
}

// Clocks of the profile of the settings, those of the registries nested in this one among them, in the order they were registered
func (r *Registry) Clocks(cfg *config.Config) []Clock {
	var out []Clock
	for _, registrant := range r.all() {
		if clocker, ok := registrant.(Clocker); ok {
			out = append(out, clocker.Clocks(cfg)...)
		}
	}
	return out
}
