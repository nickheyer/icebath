package server

import (
	"context"
	"errors"
	"os"
	"slices"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/outages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// pinning stores the provider and model registries used to resolve and validate pinned job models.
type pinning struct {
	providers *provider.Registry
	models    *models.Models
}

// Pinning configures the provider and model registries used for model pin validation.
func (s *Scheduler) Pinning(providers *provider.Registry, host *models.Models) {
	s.pins = pinning{providers: providers, models: host}
}

// mainModel returns the profile's primary provider and model, or empty strings if unset.
func (s *Scheduler) mainModel(cfg *config.Config) (string, string) {
	if s.pins.providers == nil {
		return "", ""
	}
	providerKey, modelKey, ok := s.pins.providers.Primary()
	if !ok {
		return "", ""
	}
	return cfg.GetString(providerKey), cfg.GetString(modelKey)
}

// guard checks model guards for an unattended job run and returns an error if blocked.
func (s *Scheduler) guard(ctx context.Context, cfg *config.Config, name, model string) error {
	if s.pins.models == nil || model == "" {
		return nil
	}
	if name == "" {
		name, _ = s.mainModel(cfg)
	}
	route := provider.Route{Provider: name, Model: model}
	if s.pins.providers != nil {
		if instance, ok := s.pins.providers.Instance(cfg, name); ok {
			route.Spec, route.BaseURL = instance.Spec.Name, instance.Spec.BaseURL
		}
	}
	guarded := s.pins.models.Guards(ctx, cfg, models.Pick{Route: route})
	if stopping := guarded.Stopping(); len(stopping) > 0 {
		return errors.New(guarded.Refusal(stopping, true))
	}
	return nil
}

// PinnedHere reports whether the job's pinned provider is configured in the profile.
func (s *Scheduler) PinnedHere(cfg *config.Config, job *Job) bool {
	if job.Provider == "" || s.pins.providers == nil {
		return true
	}
	_, ok := s.pins.providers.Instance(cfg, job.Provider)
	return ok
}

// JobPins makes what the profile's scheduled jobs keep by a provider's name follow a provider the profile renamed or removed, as a
// provider.Follower of the provider registry: a job pinned to it, and the delay its rate limit put on jobs (outages).
type JobPins struct {
	Scheduler *Scheduler
}

// Specs declares no provider kinds: JobPins registers only to be told of provider changes.
func (JobPins) Specs() []provider.Spec { return nil }

// Follow makes the jobs of the profile cfg is for follow change, under the store's locks, so no edit a client makes meanwhile is lost: a
// job pinned to a renamed provider is pinned to it under its new name, and one pinned to a removed provider is unpinned, model and
// provider both, so it runs on the jobs' default model, as a session's pick of a removed provider is dropped. The job is otherwise left as
// it is. A delay a renamed provider's rate limit put on jobs stays on it under its new name, and one a removed provider's put goes, since
// no job runs on it any more. Following the same change again changes nothing, so a change a crash interrupted is followed once more
// safely (provider.Registry.Changes). A change of an account changes nothing here: jobs pin no account.
func (p JobPins) Follow(ctx context.Context, cfg *config.Config, change provider.Change) ([]string, error) {
	if change.Account != "" || change.Provider == "" || change.To == change.Provider {
		return nil, nil
	}
	store := storeOf(cfg)
	names := func(provider string) bool { return provider == change.Provider }
	// The jobs and the delays are read first without their locks, so a profile none of whose jobs or delays names the provider is written
	// nothing, and gets no folder for jobs it never had.
	jobs, pinned := store.Load()
	moved := 0
	if pinned == nil && slices.ContainsFunc(jobs, func(job *Job) bool { return job != nil && names(job.Provider) }) {
		pinned = store.Change(ctx, func(jobs []*Job) ([]*Job, error) {
			moved = 0
			for _, job := range jobs {
				if job == nil || !names(job.Provider) {
					continue
				}
				moved++
				if change.To == "" {
					job.Provider, job.Model = "", ""
					continue
				}
				job.Provider = change.To
			}
			return jobs, nil
		})
	}
	held := false
	var delayed error
	if slices.ContainsFunc(p.holds(cfg).Holds, func(hold *outages.Hold) bool { return names(hold.Provider) }) {
		delayed = store.changeHolds(ctx, func(book *outages.Book) error {
			held = false
			kept := book.Holds[:0:0]
			for _, hold := range book.Holds {
				switch {
				case !names(hold.Provider):
				case change.To == "":
					held = true
					continue
				default:
					renamed := *hold
					renamed.Provider, held = change.To, true
					hold = &renamed
				}
				kept = append(kept, hold)
			}
			book.Holds = kept
			return nil
		})
	}
	if (moved > 0 && pinned == nil || held && delayed == nil) && p.Scheduler != nil {
		p.Scheduler.changed(cfg)
	}
	var said []string
	if moved > 0 && pinned == nil {
		said = append(said, strs.Count(moved, "scheduled job"))
	}
	return said, errors.Join(pinned, delayed)
}

// holds returns the delays the profile cfg is for keeps on jobs, read from disk.
func (JobPins) holds(cfg *config.Config) *outages.Book {
	data, _ := os.ReadFile(storeOf(cfg).holdsPath())
	return outages.Read(data)
}

// pinnedNote returns an explanatory note when a pinned job fails with a provider error.
func pinnedNote(job *Job, ran *runner.Run) string {
	if !pausing.Pinned(job.Provider, job.Model) || ran == nil || ran.Reply.Cause == "" {
		return ""
	}
	held := job.Model
	switch {
	case job.Model == "":
		held = "the default model on " + job.Provider
	case job.Provider != "":
		held += " on " + job.Provider
	}
	return "This job is pinned to " + held + ", so it does not use fallback models. Unpin it with /cron edit " + job.ID +
		" pinned=false, or ask the agent to unpin it, to follow the main model."
}
