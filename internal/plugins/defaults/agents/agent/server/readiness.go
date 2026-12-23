package server

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// changedReadiness is the change topic raised when whether a new message of a profile can be answered changes.
const changedReadiness = "readiness"

// readied holds, for each profile a client asked about, whether a new session of it can be answered, and follows the settings so a
// change that flips it raises a readiness change signal.
type readied struct {
	mu   sync.Mutex
	told map[string]bool
	once sync.Once
}

// readiness reports whether a message sent now to a session on route can be answered, and when it cannot, the sentence that says why
// and what to do, with the provider it concerns. A mixture answers every reply, and a model with an address of its own needs no
// provider. With no route, the profile's providers say why: none is ready, or the default provider is missing.
func (a *Agent) readiness(settings *config.Config, instance provider.Instance, route provider.Route, routeErr error) (bool, string,
	string) {
	if mixtureSet(settings) != "" {
		return true, "", ""
	}
	if routeErr == nil {
		if instance.ID == "" {
			if route.Model != "" {
				return true, "", ""
			}
			return false, "No model is chosen for new sessions. Pick one with /model.", ""
		}
		if _, err := a.credentials.View(instance, route.Model, "", a.transports.Factories()); err != nil {
			return false, strs.Filled(strs.Sentence(err.Error()), instance.Label()+" isn't ready, so the agent can't answer."), instance.ID
		}
		return true, "", ""
	}
	instances := a.providers.Instances(settings)
	ready := slices.ContainsFunc(instances, func(each provider.Instance) bool {
		_, err := a.credentials.View(each, "", "", a.transports.Factories())
		return err == nil
	})
	if !ready {
		return false, "No provider is ready. Connect one with /providers.", ""
	}
	chosen := strings.TrimSpace(settings.GetString(agentconfig.Provider))
	if chosen != "" && !slices.ContainsFunc(instances, func(each provider.Instance) bool { return each.ID == chosen }) {
		return false, "The default provider for new sessions is missing from this profile. Pick another model with /model.", chosen
	}
	return false, strs.Sentence(routeErr.Error()), chosen
}

// efforts returns the reasoning efforts the model of route offers, from the weakest, with "none" first when the model's reasoning can
// be turned off, and whether it can be: the model's own list, or provider.Efforts when it names none. A model that does not reason
// offers none.
func (a *Agent) efforts(ctx context.Context, settings *config.Config, route provider.Route) ([]string, bool) {
	if route.Model == "" {
		return nil, false
	}
	facts := a.facts(ctx, settings, route)
	if facts.Reasoning.Known && !facts.Reasoning.Takes {
		return nil, false
	}
	fields := provider.ReasoningFieldsOf(route.Mode)
	offered := facts.EffortsFor(fields.Effort)
	if len(offered) == 0 {
		offered = provider.Efforts
	}
	none := facts.TurnsOff(fields)
	var out []string
	if none {
		out = append(out, "none")
	}
	for _, effort := range offered {
		if effort != "none" && !slices.Contains(out, effort) {
			out = append(out, effort)
		}
	}
	return out, none
}

// readyFor records whether a new session of profile can be answered, and raises a readiness change signal when that changed since a
// client last asked. The first time, it starts following the settings, whose changes can change it.
func (a *Agent) readyFor(profile string, ready bool) {
	a.readied.once.Do(func() {
		stop := a.config.FollowProfiles(func() {
			a.aside(a.recheckReadiness)
		})
		context.AfterFunc(a.ctx, stop)
	})
	a.readied.mu.Lock()
	if a.readied.told == nil {
		a.readied.told = map[string]bool{}
	}
	was, known := a.readied.told[profile]
	a.readied.told[profile] = ready
	a.readied.mu.Unlock()
	if known && was != ready {
		a.raise(hooks.Change{Topic: changedReadiness, Profile: profile})
	}
}

// recheckReadiness checks again every profile a client asked about after the settings changed.
func (a *Agent) recheckReadiness() {
	a.readied.mu.Lock()
	profiles := slices.Sorted(maps.Keys(a.readied.told))
	a.readied.mu.Unlock()
	for _, profile := range profiles {
		if !a.sessions.HasProfile(profile) {
			continue
		}
		a.chatFor(a.ctx, a.config.In(profile))
	}
}
