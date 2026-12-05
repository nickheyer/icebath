// Package scheduler registers outside schedulers from a profile's extensions. Each is a clock that the profile's job scheduler can pick by
// name. icebath repeatedly asks the extension which jobs to fire, and claims each fire so two icebaths never run the same fire. When an
// extension stops, is updated or stops answering, icebath's built-in clock runs the jobs until the extension starts again, and the cron
// doctor and the Jobs screen report this
package scheduler

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/runner"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the schedulers of extensions, as a call names it
var kind = extensions.KindOf(&protocolv1.CronScheduler{})

const (
	// Longest the start of a scheduler may take, one ask of what to fire, which a program may hold until something is due, and the
	// other asks
	startLimit = 30 * time.Second
	pollLimit  = 2 * time.Minute
	quickLimit = 10 * time.Second
	// Least and most wait between two asks the scheduler may name
	leastWait = time.Second
	mostWait  = 5 * time.Minute
)

// How a fire a scheduler of an extension asked for ended, as monitoring counts it
const (
	fireRan     = "fired"
	fireRefused = "refused"
	fireFailed  = "failed"
)

// Kind of event of a fire a scheduler of an extension asked for
const fireAsked = "icebath.extensions.scheduler.fire"

type clocks struct {
	host    *extensions.Extensions
	metrics *monitoring.Registry
	mu      sync.Mutex
	// Handle of the start of each scheduler deciding, by profile, extension and key
	handles map[string]string
}

func Register(registry *runner.Registry, kinds *extensions.Registry, metrics *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "job scheduler", Spec: &protocolv1.CronScheduler{}, Grant: "scheduler",
		Trust: "Decides when your scheduled jobs run: it can run any job at any time, or block any job from running."}}})
	c := &clocks{host: kinds.Host(), metrics: metrics, handles: map[string]string{}}
	registry.Register(c)
	metrics.Register(c)
}

// Sources returns nil because clocks do not start runs themselves
func (*clocks) Sources() []runner.Source { return nil }

// Schedulers the extensions of the profile bring, as their code last registered them, a name once and only one a setting can hold. The
// extensions of a profile none of whose code ran yet are started in the background, so their schedulers are there at the next look
func (c *clocks) Clocks(cfg *config.Config) []runner.Clock {
	known := c.host.Known(cfg.Profile())
	if len(known) == 0 && !extensions.Safe(cfg) {
		c.host.Go(func() { c.host.Guests(cfg) })
	}
	var out []runner.Clock
	taken := map[string]bool{}
	for _, guest := range known {
		for _, item := range extensions.Specs[protocolv1.CronScheduler](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			out = append(out, c.clock(guest.Extension(), item.Key, item.Spec, name))
		}
	}
	return out
}

// Key of the start of a scheduler of an extension of a profile
func started(profile, extension, key string) string {
	return profile + "\x00" + extension + "\x00" + key
}

// The clock one registration of an extension brings
func (c *clocks) clock(e *extensions.Extension, key string, spec *protocolv1.CronScheduler, name string) runner.Clock {
	title, needs := cmp.Or(strings.TrimSpace(spec.GetTitle()), name), spec.GetNeeds()
	out := runner.Clock{Name: name, Title: title, About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "From the extension "+e.Title()),
		Lacks: func(cfg *config.Config) string {
			if variable := extensions.Unset(cfg, needs); variable != "" {
				return variable + " is not set, which the extension " + e.Title() + " needs to decide when the jobs run."
			}
			for _, guest := range c.host.Known(cfg.Profile()) {
				if guest.Extension().Name == e.Name && !guest.Running() {
					if held := guest.Held(); held != nil {
						return "The extension " + e.Title() + " is not started again: " + strs.Lower(strs.Full(held.Error()))
					}
				}
			}
			return ""
		},
		Run: func(ctx context.Context, cfg *config.Config, fires runner.Fires) error {
			return c.run(ctx, cfg, e, key, spec, fires)
		}}
	if spec.GetMirrors() {
		out.Changed = func(ctx context.Context, cfg *config.Config, jobs []runner.Job) error {
			guest, ok := c.host.Runs(cfg.Profile(), e.Name)
			c.mu.Lock()
			handle := c.handles[started(cfg.Profile(), e.Name, key)]
			c.mu.Unlock()
			if !ok || handle == "" {
				// It is told the jobs as they stand when it starts again
				return nil
			}
			return guest.Ask(ctx, kind, key, &protocolv1.ClockJobs{Handle: handle, Jobs: clockJobs(jobs)}, nil, quickLimit)
		}
	}
	if spec.GetRegisters() {
		out.Register = func(ctx context.Context, cfg *config.Config, job runner.Job) error {
			guest, err := c.host.Up(cfg, e.Name)
			if err != nil {
				return err
			}
			return guest.Call(ctx, kind, key, &protocolv1.ClockRegister{Job: clockJob(job)}, nil, quickLimit)
		}
	}
	if spec.GetRecovers() {
		out.Recover = func(ctx context.Context, cfg *config.Config) (int, error) {
			guest, err := c.host.Up(cfg, e.Name)
			if err != nil {
				return 0, err
			}
			var recovered protocolv1.ClockRecovered
			err = guest.Call(ctx, kind, key, &protocolv1.ClockRecover{}, &recovered, quickLimit)
			return int(recovered.GetCount()), err
		}
	}
	return out
}

// A job as a scheduler is told of it
func clockJob(job runner.Job) *protocolv1.ClockJob {
	out := &protocolv1.ClockJob{Id: job.ID, Name: job.Name, Kind: job.Kind, Expr: job.Expr, Schedule: job.Schedule, Zone: job.Zone, On: job.On}
	if !job.Next.IsZero() {
		out.Next = job.Next.UnixMilli()
	}
	return out
}

// Jobs as a scheduler is told of them
func clockJobs(jobs []runner.Job) []*protocolv1.ClockJob {
	out := make([]*protocolv1.ClockJob, len(jobs))
	for i, job := range jobs {
		out[i] = clockJob(job)
	}
	return out
}

// Has the scheduler of the extension decide for the profile until ctx ends: started with the jobs as they stand, then asked over and over
// which to fire, each fire claimed and run through the scheduler of jobs and what came of it told at the next ask. An extension that stops,
// starts its code again or ends the asking ends this, its words the failure the scheduler of jobs says
func (c *clocks) run(ctx context.Context, cfg *config.Config, e *extensions.Extension, key string, spec *protocolv1.CronScheduler,
	fires runner.Fires) error {
	guest, err := c.host.Up(cfg, e.Name)
	if err != nil {
		return err
	}
	if spec.GetChecks() {
		var ready protocolv1.Ready
		if err := guest.Call(ctx, kind, key, &protocolv1.ClockCheck{}, &ready, quickLimit); err != nil {
			return err
		}
		if !ready.GetOk() {
			return errors.New("The extension " + e.Title() + " says its scheduler can't decide now.")
		}
	}
	jobs, err := fires.Due(ctx)
	if err != nil {
		return err
	}
	var start protocolv1.ClockStarted
	if err := guest.Call(ctx, kind, key, &protocolv1.ClockStart{Jobs: clockJobs(jobs)}, &start, startLimit); err != nil {
		return err
	}
	handle, at := start.GetHandle(), started(cfg.Profile(), e.Name, key)
	c.mu.Lock()
	c.handles[at] = handle
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.handles[at] == handle {
			delete(c.handles, at)
		}
		c.mu.Unlock()
		if running, ok := c.host.Runs(cfg.Profile(), e.Name); ok {
			running.Ask(context.Background(), kind, key, &protocolv1.ClockStop{Handle: handle}, nil, quickLimit)
		}
	}()
	var answers []*protocolv1.ClockTold
	for {
		running, ok := c.host.Runs(cfg.Profile(), e.Name)
		switch {
		case !ok:
			return errors.New("The extension " + e.Title() + " stopped while it decided when the jobs run.")
		case running != guest:
			return errors.New("The extension " + e.Title() + " was updated, so its scheduler starts again.")
		}
		var asked protocolv1.ClockFires
		err := running.Ask(ctx, kind, key, &protocolv1.ClockPoll{Handle: handle, Told: answers}, &asked, pollLimit)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			return err
		}
		if lost := strings.TrimSpace(asked.GetLost()); lost != "" {
			return errors.New(strs.Full(lost))
		}
		answers = nil
		for _, fire := range asked.GetFires() {
			answers = append(answers, c.fire(ctx, fires, fire))
		}
		wait := min(max(asked.GetWait().AsDuration(), 0), mostWait)
		if len(asked.GetFires()) == 0 {
			wait = max(wait, leastWait)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// Claims and runs one fire the scheduler asked for, answering what came of it
func (c *clocks) fire(ctx context.Context, fires runner.Fires, fire *protocolv1.ClockFire) *protocolv1.ClockTold {
	out := &protocolv1.ClockTold{Job: fire.GetJob()}
	claim, err := fires.Claim(ctx, fire.GetJob(), fire.GetForce(), fire.GetManual())
	outcome := fireRefused
	switch {
	case err != nil:
		out.Why, outcome = strs.Full(err.Error()), fireFailed
	case claim == nil:
		out.Why = "Another claim holds it, its occurrence fired already, it is not due, or it is gone."
	default:
		if err := fires.Fire(ctx, claim); err != nil {
			out.Why, outcome = strs.Full(err.Error()), fireFailed
			break
		}
		out.Fired, outcome = true, fireRan
		if !claim.At.IsZero() {
			out.At = claim.At.UnixMilli()
		}
	}
	if host := c.metrics.Host(); host != nil {
		host.Tell(monitoring.Event{Name: fireAsked, Labels: map[string]string{"outcome": outcome}})
	}
	return out
}

func (*clocks) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: fireAsked, About: "A scheduler of an extension asked for a fire of a job",
		Labels: []monitoring.Label{{Name: "outcome", Values: []string{fireRan, fireRefused, fireFailed}}}}}
}

func (*clocks) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.extensions.scheduler.fires",
		About: "Fires of jobs the schedulers of extensions asked for, by how each ended", Unit: "{fire}", Kind: monitoring.Counter,
		Labels: []monitoring.Label{{Name: "outcome"}}, From: fireAsked}}
}
