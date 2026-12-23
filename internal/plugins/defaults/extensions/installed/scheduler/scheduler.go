// Package scheduler registers external job schedulers from profile extensions.
// icebath polls the active scheduler for due jobs and claims each run to prevent duplicate execution.
// If an extension stops or stops responding, icebath falls back to its built-in clock and reports the status in doctor and the Jobs view.
package scheduler

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind is the extension protocol identifier for job schedulers.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.CronScheduler{}) })

const (
	// Timeout limits for starting a scheduler, polling for due jobs, and quick RPC calls.
	startLimit = 30 * time.Second
	pollLimit  = 2 * time.Minute
	quickLimit = 10 * time.Second
	// Minimum and maximum delay between scheduler poll requests.
	leastWait = time.Second
	mostWait  = 5 * time.Minute
)

// Monitoring outcome labels for extension scheduler job triggers.
const (
	fireRan     = "fired"
	fireRefused = "refused"
	fireFailed  = "failed"
)

// fireAsked is the monitoring event name for scheduler job triggers.
const fireAsked = "icebath.extensions.scheduler.fire"

type clocks struct {
	host    *extensions.Extensions
	metrics *monitoring.Registry
	mu      sync.Mutex
	// handles stores active scheduler handle IDs keyed by profile, extension, and registration key.
	handles map[string]string
}

func Register(registry *runner.Registry, kinds *extensions.Registry, metrics *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "job scheduler", Spec: &protocolv1.CronScheduler{}, Grant: "scheduler",
		Trust: "Decides when your scheduled jobs run: it can run any job at any time, or block any job from running."}}})
	c := &clocks{host: kinds.Host(), metrics: metrics, handles: map[string]string{}}
	registry.Register(c)
	metrics.Register(c)
}

// Sources returns nil because clocks do not trigger runs independently.
func (*clocks) Sources() []runner.Source { return nil }

// Clocks returns job schedulers registered by initialized extensions for a profile, starting uninitialized extensions in the background.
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

// started returns the map key for an active scheduler handle.
func started(profile, extension, key string) string {
	return profile + "\x00" + extension + "\x00" + key
}

// clock builds a runner.Clock from an extension scheduler registration.
func (c *clocks) clock(e *extensions.Extension, key string, spec *protocolv1.CronScheduler, name string) runner.Clock {
	title, needs := cmp.Or(strings.TrimSpace(spec.GetTitle()), name), spec.GetNeeds()
	out := runner.Clock{Name: name, Title: title, About: cmp.Or(strings.TrimSpace(spec.GetAbout()), "Provided by extension "+e.Title()),
		Lacks: func(cfg *config.Config) string {
			if variable := extensions.Unset(cfg, needs); variable != "" {
				return variable + " is not set, which extension " + e.Title() + " requires to schedule jobs."
			}
			for _, guest := range c.host.Known(cfg.Profile()) {
				if guest.Extension().Name == e.Name && !guest.Running() {
					if held := guest.Held(); held != nil {
						return "Extension " + e.Title() + " is not running: " + strs.Lower(strs.Full(held.Error()))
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
				// The extension receives the current job list when it restarts.
				return nil
			}
			return guest.Ask(ctx, kind(), key, &protocolv1.ClockJobs{Handle: handle, Jobs: clockJobs(jobs)}, nil, quickLimit)
		}
	}
	if spec.GetRegisters() {
		out.Register = func(ctx context.Context, cfg *config.Config, job runner.Job) error {
			guest, err := c.host.Up(cfg, e.Name)
			if err != nil {
				return err
			}
			return guest.Call(ctx, kind(), key, &protocolv1.ClockRegister{Job: clockJob(job)}, nil, quickLimit)
		}
	}
	if spec.GetRecovers() {
		out.Recover = func(ctx context.Context, cfg *config.Config) (int, error) {
			guest, err := c.host.Up(cfg, e.Name)
			if err != nil {
				return 0, err
			}
			var recovered protocolv1.ClockRecovered
			err = guest.Call(ctx, kind(), key, &protocolv1.ClockRecover{}, &recovered, quickLimit)
			return int(recovered.GetCount()), err
		}
	}
	return out
}

// clockJob converts a runner.Job to the protocol ClockJob message.
func clockJob(job runner.Job) *protocolv1.ClockJob {
	out := &protocolv1.ClockJob{Id: job.ID, Name: job.Name, Kind: job.Kind, Expr: job.Expr, Schedule: job.Schedule, Zone: job.Zone, On: job.On}
	if !job.Next.IsZero() {
		out.Next = job.Next.UnixMilli()
	}
	return out
}

// clockJobs converts a slice of runner.Job values to protocol ClockJob messages.
func clockJobs(jobs []runner.Job) []*protocolv1.ClockJob {
	out := make([]*protocolv1.ClockJob, len(jobs))
	for i, job := range jobs {
		out[i] = clockJob(job)
	}
	return out
}

// run drives an extension scheduler loop until ctx is canceled, polling for due jobs and claiming each trigger.
func (c *clocks) run(ctx context.Context, cfg *config.Config, e *extensions.Extension, key string, spec *protocolv1.CronScheduler,
	fires runner.Fires) error {
	guest, err := c.host.Up(cfg, e.Name)
	if err != nil {
		return err
	}
	if spec.GetChecks() {
		var ready protocolv1.Ready
		if err := guest.Call(ctx, kind(), key, &protocolv1.ClockCheck{}, &ready, quickLimit); err != nil {
			return err
		}
		if !ready.GetOk() {
			return errors.New("Extension " + e.Title() + " reported that its scheduler is not ready.")
		}
	}
	jobs, err := fires.Due(ctx)
	if err != nil {
		return err
	}
	var start protocolv1.ClockStarted
	if err := guest.Call(ctx, kind(), key, &protocolv1.ClockStart{Jobs: clockJobs(jobs)}, &start, startLimit); err != nil {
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
			running.Ask(context.Background(), kind(), key, &protocolv1.ClockStop{Handle: handle}, nil, quickLimit)
		}
	}()
	var answers []*protocolv1.ClockTold
	for {
		running, ok := c.host.Runs(cfg.Profile(), e.Name)
		switch {
		case !ok:
			return errors.New("Extension " + e.Title() + " stopped while scheduling jobs.")
		case running != guest:
			return errors.New("Extension " + e.Title() + " was updated, restarting scheduler.")
		}
		var asked protocolv1.ClockFires
		err := running.Ask(ctx, kind(), key, &protocolv1.ClockPoll{Handle: handle, Told: answers}, &asked, pollLimit)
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

// fire claims and runs a single job trigger requested by the scheduler.
func (c *clocks) fire(ctx context.Context, fires runner.Fires, fire *protocolv1.ClockFire) *protocolv1.ClockTold {
	out := &protocolv1.ClockTold{Job: fire.GetJob()}
	claim, err := claimed(ctx, fires, fire)
	outcome := fireRefused
	switch {
	case err != nil:
		out.Why, outcome = strs.Full(err.Error()), fireFailed
	case claim == nil:
		out.Why = "Job already claimed, already fired, not due, or missing."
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
	return []monitoring.Happening{{Name: fireAsked, About: "Extension scheduler requested a job trigger",
		Labels: []monitoring.Label{{Name: "outcome", Values: []string{fireRan, fireRefused, fireFailed}}}}}
}

func (*clocks) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.extensions.scheduler.fires",
		About: "Job triggers requested by extension schedulers, by outcome", Unit: "{fire}", Kind: monitoring.Counter,
		Labels: []monitoring.Label{{Name: "outcome"}}, From: fireAsked}}
}

// claimed claims fire's job, naming the occurrence the scheduler armed it for when it sent one, so a redelivery of a past occurrence a run
// already took is refused rather than run twice.
func claimed(ctx context.Context, fires runner.Fires, fire *protocolv1.ClockFire) (*runner.Claim, error) {
	if armed, ok := fires.(runner.Armed); ok && fire.GetAt() != 0 {
		return armed.ClaimAt(ctx, fire.GetJob(), time.UnixMilli(fire.GetAt()), fire.GetForce(), fire.GetManual())
	}
	return fires.Claim(ctx, fire.GetJob(), fire.GetForce(), fire.GetManual())
}
