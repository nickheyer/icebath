package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	delegationconfig "github.com/lotekrelay/icebath/v2/internal/delegation/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// placement describes the resolved execution route for a single subagent task.
type placement struct {
	// Target profile for the session when routed via profile.
	profile    string
	viaProfile bool
	// Provider ID and model override, or empty to inherit the parent's configuration.
	provider string
	model    string
	// Backend-supplied route and run handle, or nil when using a profile provider.
	fixed *provider.Route
	runs  *delegation.Run
	// Reasoning effort level, or empty to inherit the parent's setting.
	effort string
	// Extra request fields (including speed tier overrides) and resolved service tier.
	extra  map[string]any
	tier   string
	tiered bool
	// Fallback models, or nil to inherit the parent's fallback chain.
	fallbacks []string
	// True when pinned to an explicit provider, model, or backend run so parent fallbacks are skipped.
	pinned bool
	// Routing metadata reported in results, or nil when using an unlabeled default backend route.
	report *routed
	// Failure reason when the task was refused while siblings continue.
	refusal string
}

// place resolves execution placements for tasks using the active delegation backend, returning per-task refusals or a batch-wide error.
func (a *Agent) place(parent *run, cfg *config.Config, tasks []*task) ([]*placement, string) {
	backend, err := a.delegation.Active(cfg)
	if err != nil {
		return nil, err.Error()
	}
	declared := backend.Declared(cfg)
	cache := map[string]*placement{}
	out := make([]*placement, len(tasks))
	for i, t := range tasks {
		p, err := a.placeOne(parent, cfg, backend, declared, t, cache)
		if err != nil {
			refusal, ok := errors.AsType[*delegation.Refusal](err)
			if !ok {
				refusal = &delegation.Refusal{Message: err.Error()}
			}
			p = &placement{report: &routed{Backend: backend.Name, Refused: true}, refusal: refusal.Message}
		}
		out[i] = p
	}
	return out, ""
}

func (a *Agent) placeOne(parent *run, cfg *config.Config, backend delegation.Backend, declared []delegation.Parameter, t *task,
	cache map[string]*placement) (*placement, error) {
	route, err := routeTask(cfg, a.delegation.Of(cfg), backend, declared, t)
	if err != nil {
		return nil, err
	}
	if route.Profile == "" && route.ReasoningEffort != "" && route.ReasoningEffort != strings.TrimSpace(cfg.GetString(delegationconfig.ReasoningEffort)) &&
		!slices.Contains(provider.Efforts, strings.ToLower(route.ReasoningEffort)) {
		return nil, &delegation.Refusal{Message: fmt.Sprintf("Task %d: unknown reasoning_effort %q on this route. Use none or one of: %s.", t.index,
			route.ReasoningEffort, strings.Join(provider.Efforts[1:], ", "))}
	}
	// Inherit configured subagent fallbacks when the route specifies none.
	if route.Profile == "" && route.Fallbacks == nil {
		route.Fallbacks = delegationconfig.SubagentFallbacks(cfg)
	}
	label := route.Label
	route.Label = ""
	key, _ := json.Marshal(route)
	p, ok := cache[string(key)]
	if !ok {
		if p, err = a.resolveRoute(parent, cfg, route, backend.Name); err != nil {
			return nil, err
		}
		cache[string(key)] = p
	}
	copied := *p
	if label != "" || backend.Name != delegation.Default {
		report := routed{Backend: backend.Name, Label: label}
		copied.report = &report
	}
	return &copied, nil
}

// routeTask validates task parameters against the backend's declarations and resolves its delegation.Route.
func routeTask(cfg *config.Config, backends []delegation.Backend, backend delegation.Backend, declared []delegation.Parameter, t *task) (delegation.Route, error) {
	known := map[string]map[string]any{}
	for _, p := range declared {
		known[p.Name] = p.Schema
	}
	var undeclared []string
	reserved := delegation.Reserved()
	for name, value := range t.raw {
		if _, ok := known[name]; value != nil && !ok && !reserved[name] {
			undeclared = append(undeclared, name)
		}
	}
	slices.Sort(undeclared)
	if len(undeclared) > 0 {
		return delegation.Route{}, &delegation.Refusal{Message: undeclaredRefusal(cfg, backends, backend, t.index, undeclared)}
	}
	params := map[string]any{}
	for _, name := range slices.Sorted(maps.Keys(known)) {
		value, ok := t.raw[name]
		if !ok || value == nil {
			continue
		}
		if enum, ok := known[name]["enum"].([]any); ok && !slices.ContainsFunc(enum, func(allowed any) bool { return fmt.Sprint(allowed) == fmt.Sprint(value) }) {
			parts := make([]string, len(enum))
			for i, v := range enum {
				parts[i] = fmt.Sprint(v)
			}
			return delegation.Route{}, &delegation.Refusal{Message: fmt.Sprintf("Task %d: %q must be one of %s (got %q).", t.index, name,
				strings.Join(parts, ", "), fmt.Sprint(value))}
		}
		params[name] = value
	}
	route, err := func() (route delegation.Route, err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("%v", r)
			}
		}()
		return backend.Route(cfg, delegation.Task{Index: t.index, Goal: t.goal, Context: t.context, Params: params})
	}()
	if err == nil {
		return route, nil
	}
	if refusal, ok := errors.AsType[*delegation.Refusal](err); ok {
		return route, &delegation.Refusal{Message: fmt.Sprintf("Task %d: %s", t.index, refusal.Message)}
	}
	log.Warn().Err(err).Msgf("delegation provider %s.route_task() raised", backend.Name)
	return route, &delegation.Refusal{Message: fmt.Sprintf("Task %d: delegation backend %q failed: %s", t.index, backend.Name, err)}
}

// undeclaredRefusal formats an error explaining why undeclared parameters were rejected and how to refresh delegate_task if another backend owns them.
func undeclaredRefusal(cfg *config.Config, backends []delegation.Backend, backend delegation.Backend, index int, names []string) string {
	quotedNames := make([]string, len(names))
	for i, n := range names {
		quotedNames[i] = "'" + n + "'"
	}
	listed := strings.Join(quotedNames, ", ")
	var owners []string
	for _, other := range backends {
		if strings.EqualFold(other.Name, backend.Name) {
			continue
		}
		if slices.ContainsFunc(other.Declared(cfg), func(p delegation.Parameter) bool { return slices.Contains(names, p.Name) }) {
			owners = append(owners, "'"+strings.ToLower(other.Name)+"'")
		}
	}
	slices.Sort(owners)
	owners = slices.Compact(owners)
	head := fmt.Sprintf("Task %d: the delegation backend is '%s', which does not take %s", index, backend.Name, listed)
	fix := fmt.Sprintf("run `/delegation %s now` to build this session's delegate_task for '%s' again, or start a new session",
		strings.ToLower(backend.Name), backend.Name)
	if len(owners) > 0 {
		return fmt.Sprintf("%s (declared by %s), so this task was not started. This session's delegate_task was built for another backend: %s.",
			head, strings.Join(owners, ", "), fix)
	}
	return head + ", and no installed delegation backend does, so this task was not started. Resend it without " + listed +
		". If this session's delegate_task tool offers " + listed + ", " + fix + "."
}

// resolveRoute converts a delegation.Route into a concrete placement from a backend run, profile, explicit provider, or parent settings.
func (a *Agent) resolveRoute(parent *run, cfg *config.Config, route delegation.Route, backend string) (*placement, error) {
	if run := route.Runs; run != nil {
		fixed := run.Route()
		return &placement{profile: parent.profileName(), model: run.Model, fixed: &fixed, runs: run, pinned: true}, nil
	}
	if profile := strings.TrimSpace(route.Profile); profile != "" {
		settings, err := a.config.Of(profile)
		if err != nil {
			return nil, &delegation.Refusal{Message: err.Error()}
		}
		if _, _, err := a.routeModelBy(settings, "", settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model), a.looking()); err != nil {
			return nil, &delegation.Refusal{Message: fmt.Sprintf("Profile at %s does not have a usable model provider: %s", a.config.ProfileDir(profile), err)}
		}
		return &placement{profile: profile, viaProfile: true, pinned: true}, nil
	}
	p := &placement{profile: parent.profileName(), model: strings.TrimSpace(route.Model), fallbacks: route.Fallbacks}
	extra := map[string]any{}
	for key, value := range route.RequestOverrides {
		if key == "extra_body" {
			if body, ok := value.(map[string]any); ok {
				maps.Copy(extra, body)
			}
			continue
		}
		extra[key] = value
	}
	if name := strings.TrimSpace(route.Provider); name != "" {
		settings := a.config.In(p.profile)
		instance, ok := a.provider(settings, name)
		if !ok {
			return nil, &delegation.Refusal{Message: fmt.Sprintf("Subagents cannot run on %s: the profile does not have a provider with that id. Pick a "+
				"provider under Subagents in /settings, or add it in /providers.", name)}
		}
		model := cmp.Or(p.model, a.models.Host().DefaultModel(settings, instance))
		if _, err := a.credentials.View(instance, model, "", a.transports.Factories()); err != nil {
			return nil, &delegation.Refusal{Message: fmt.Sprintf("Subagents can't run on %s, so no subagent starts. %s", instance.Label(),
				strs.Full(err.Error()))}
		}
		p.provider, p.pinned = instance.ID, true
	}
	// Apply unattended model safeguards when the subagent overrides the parent's provider or model.
	if p.provider != "" || p.model != "" {
		if _, route, err := a.parentRoute(parent, p); err == nil {
			if err := a.models.Host().Unattended(a.ctx, a.config.In(p.profile), route, ""); err != nil {
				return nil, &delegation.Refusal{Message: err.Error()}
			}
		}
	}
	p.pinned = p.pinned || p.model != ""
	p.effort = strings.ToLower(strings.TrimSpace(route.ReasoningEffort))
	if p.effort != "" && !slices.Contains(provider.Efforts, p.effort) {
		log.Warn().Msgf("Unknown delegation.reasoning_effort '%s', inheriting parent level", p.effort)
		p.effort = ""
	}
	switch tier, speed := strings.TrimSpace(route.ServiceTier), strings.TrimSpace(route.Speed); {
	case tier != "":
		fields, facts, err := a.tierFields(parent, p, tier)
		if err != nil {
			return nil, err
		}
		extra, p.tiered = withSpeed(facts, extra, fields), true
	case speed != "":
		if fields, facts, ok := a.askedSpeed(parent, p, speed); ok {
			extra, p.tiered = withSpeed(facts, extra, fields), true
		}
	}
	if len(extra) > 0 {
		p.extra = extra
	}
	return p, nil
}

// tierFields returns request fields and model facts for a task's explicit service tier, refusing unknown or unsupported tiers.
func (a *Agent) tierFields(parent *run, p *placement, word string) (map[string]any, provider.Facts, error) {
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		return nil, provider.Facts{}, &delegation.Refusal{Message: fmt.Sprintf("Unknown service_tier '%s'. Use normal, slow, fast, or ultrafast.", word)}
	}
	p.tier = tier
	if tier == "" {
		return nil, provider.Facts{}, nil
	}
	fields, facts, model, kind := a.placedTier(parent, p, tier)
	if len(fields) == 0 {
		where := ""
		if model != "" {
			where += " for model '" + model + "'"
		}
		if on := cmp.Or(p.provider, kind); on != "" {
			where += " on provider '" + on + "'"
		}
		return nil, facts, &delegation.Refusal{Message: fmt.Sprintf("service_tier '%s' is not available%s. Omit service_tier or choose a model/provider "+
			"that offers it.", word, where)}
	}
	return fields, facts, nil
}

// askedSpeed returns request fields and model facts for a configured speed setting, returning false if the speed name is invalid.
func (a *Agent) askedSpeed(parent *run, p *placement, word string) (map[string]any, provider.Facts, bool) {
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		log.Warn().Msgf("Unknown delegation.service_tier '%s', subagents use their parent session's speed", word)
		return nil, provider.Facts{}, false
	}
	if tier == "" {
		return nil, provider.Facts{}, true
	}
	fields, facts, _, _ := a.placedTier(parent, p, tier)
	if len(fields) > 0 {
		p.tier = tier
	}
	return fields, facts, true
}

// tune applies per-call effort and speed overrides on top of the resolved placement.
func (a *Agent) tune(parent *run, p *placement, how delegating) {
	if effort := strings.ToLower(strings.TrimSpace(how.effort)); slices.Contains(provider.Efforts, effort) {
		p.effort = effort
	}
	if speed := strings.TrimSpace(how.speed); speed != "" {
		if fields, facts, ok := a.askedSpeed(parent, p, speed); ok {
			p.extra, p.tiered = withSpeed(facts, p.extra, fields), true
		}
	}
}

// placedTier returns request fields, model facts, model ID, and provider spec for tier on the placement's route.
func (a *Agent) placedTier(parent *run, p *placement, tier string) (map[string]any, provider.Facts, string, string) {
	var route provider.Route
	switch {
	case p.fixed != nil:
		route = *p.fixed
	default:
		_, routed, err := a.parentRoute(parent, p)
		if err != nil {
			return nil, provider.Facts{ID: p.model}, p.model, ""
		}
		route = routed
	}
	route.Model = cmp.Or(p.model, route.Model)
	facts := a.facts(a.ctx, a.config.In(p.profile), route)
	return speedFields(tier, facts, route.Mode), facts, route.Model, route.Spec
}

// parentRoute resolves the provider instance and route from the placement's provider or the parent's configured settings, ignoring
// transient fallback or mixture state.
func (a *Agent) parentRoute(parent *run, p *placement) (provider.Instance, provider.Route, error) {
	if p.provider != "" {
		return a.routeForBy(a.config.In(p.profile), p.provider, p.model, a.looking())
	}
	// This uses the parent's configured settings rather than per-turn, fallback, or mixture overrides.
	instance, route, err := a.routeBy(parent, a.ownSettings(parent), a.viewing(parent))
	if err == nil && p.model != "" {
		route, err = a.viewing(parent).Route(instance, p.model)
	}
	return instance, route, err
}
