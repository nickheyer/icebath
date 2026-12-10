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
	return "This job is pinned to " + held + ", so it does not use fallback models. Unpin it on the Jobs screen, " +
		"or ask the agent to unpin it, to follow the main model."
}
