package server

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/cron/pausing"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
)

// The hosts a pin asks: the provider host, whose Primary names the settings of the main model a pin takes, and the models host, whose
// guards a pin is asked of
type pinning struct {
	providers *provider.Registry
	models    *models.Models
}

// Hands over the provider host and the models host, which a pin of a job's model asks
func (s *Scheduler) Pinning(providers *provider.Registry, host *models.Models) {
	s.pins = pinning{providers: providers, models: host}
}

// The main model of the profile and its provider, as the settings new sessions take them from hold them. Empty where nothing names them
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

// Why the job may not run on the model it is pinned to or names, in the words of the guards of the models host (item 82) where they would
// stop a run nobody can ask, as each run of a job is. nil where nothing stops it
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

// Whether the provider the job is pinned to is one the profile has, true for a job that is not pinned or names no provider
func (s *Scheduler) PinnedHere(cfg *config.Config, job *Job) bool {
	if job.Provider == "" || s.pins.providers == nil {
		return true
	}
	_, ok := s.pins.providers.Instance(cfg, job.Provider)
	return ok
}

// What the failure of a pinned job's provider adds to its notice, alpha's rule in words: it does not fall back, and how to have it follow
// the main model. Empty for a job not pinned or a failure not of its provider
func pinnedNote(job *Job, ran *runner.Run) string {
	if !pausing.Pinned(job.Provider, job.Model) || ran == nil || ran.Reply.Cause == "" {
		return ""
	}
	held := job.Model
	switch {
	case job.Model == "":
		held = "the default model of " + job.Provider
	case job.Provider != "":
		held += " on " + job.Provider
	}
	return "This job is pinned to " + held + ", so it does not fall back to the profile's fallback models. Unpin it on the Jobs screen, " +
		"or ask the agent to unpin it, to have it follow the main model."
}
