package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Providers whose own SDK routes a model, which an endpoint of a subagent's own does not stand in for
var nativeProviders = map[string]bool{"bedrock": true, "vertex": true, "google": true, "google-genai": true}

// Where one task's subagent runs, as its route resolves here
type placement struct {
	// Profile its session runs on, whose own main model, keys, reasoning and fallbacks a profile route takes
	profile    string
	viaProfile bool
	// Provider of that profile and model it runs on, each empty to take what the agent that delegated runs on
	provider string
	model    string
	// Route of an endpoint of its own outside the profile's providers, nil for one of its providers
	fixed *provider.Route
	// How hard it thinks, empty for the parent's level
	effort string
	// Fields its requests carry, a speed tier's among them; the tier, and whether the route asked for one, normal included, which the
	// speed setting of the session gives way to
	extra  map[string]any
	tier   string
	tiered bool
	// Models it falls back to, nil for the parent's chain
	fallbacks []string
	// The route names its own provider, endpoint or model, so the parent's fallbacks do not follow it
	pinned bool
	// What the results say it ran on, nil for the default backend's unlabelled route
	report *routed
	// Why the task was refused, its siblings still started
	refusal string
}

// Placements of the tasks from the backend the settings select, each task refused alone when its route is no good; the refusal of the
// whole call when no backend can run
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
	route, err := routeTask(cfg, backend, declared, t)
	if err != nil {
		return nil, err
	}
	if route.Profile == "" && route.ReasoningEffort != "" && route.ReasoningEffort != strings.TrimSpace(cfg.GetString(delegationconfig.ReasoningEffort)) &&
		!slices.Contains(provider.Efforts, strings.ToLower(route.ReasoningEffort)) {
		return nil, &delegation.Refusal{Message: fmt.Sprintf("Task %d: unknown reasoning_effort %q on this route. Use none or one of: %s.", t.index,
			route.ReasoningEffort, strings.Join(provider.Efforts[1:], ", "))}
	}
	if route.Profile == "" && route.Fallbacks == nil && cfg.Stored(delegationconfig.Fallbacks) != nil {
		route.Fallbacks = cfg.GetStringSlice(delegationconfig.Fallbacks)
		if route.Fallbacks == nil {
			route.Fallbacks = []string{}
		}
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

// Route of one task from the backend, its parameters checked against those the backend declares
func routeTask(cfg *config.Config, backend delegation.Backend, declared []delegation.Parameter, t *task) (delegation.Route, error) {
	known := map[string]map[string]any{}
	for _, p := range declared {
		known[p.Name] = p.Schema
	}
	var undeclared []string
	for name, value := range t.raw {
		if _, ok := known[name]; value != nil && !ok && !delegation.Reserved[name] {
			undeclared = append(undeclared, name)
		}
	}
	slices.Sort(undeclared)
	if len(undeclared) > 0 {
		return delegation.Route{}, &delegation.Refusal{Message: undeclaredRefusal(backend, t.index, undeclared)}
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

// Why a task carrying parameters the backend does not take was not started, naming the backends that do
func undeclaredRefusal(backend delegation.Backend, index int, names []string) string {
	quotedNames := make([]string, len(names))
	for i, n := range names {
		quotedNames[i] = "'" + n + "'"
	}
	listed := strings.Join(quotedNames, ", ")
	head := fmt.Sprintf("Task %d: the delegation backend is '%s', which does not take %s", index, backend.Name, listed)
	fix := fmt.Sprintf("run `/delegation %s` to make '%s' the profile's backend, and the next message rebuilds delegate_task for it", backend.Name, backend.Name)
	return head + ", and no other declares them, so this task was not started. Resend it without " + listed + ". If this session's " +
		"delegate_task tool offers " + listed + ", " + fix + "."
}

// Placement of a route: one the backend runs its own way, a profile's own, an endpoint of its own, a provider of the profile, or what the
// parent runs on
func (a *Agent) resolveRoute(parent *run, cfg *config.Config, route delegation.Route, backend string) (*placement, error) {
	if run := route.Runs; run != nil {
		fixed := run.Route()
		return &placement{profile: parent.profileName(), model: run.Model, fixed: &fixed, pinned: true}, nil
	}
	if profile := strings.TrimSpace(route.Profile); profile != "" {
		settings, err := a.config.Of(profile)
		if err != nil {
			return nil, &delegation.Refusal{Message: err.Error()}
		}
		if _, _, err := a.routeModel(settings, "", settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model)); err != nil {
			return nil, &delegation.Refusal{Message: fmt.Sprintf("Profile at %s has no usable model provider: %s", a.config.ProfileDir(profile), err)}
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
	name, base := strings.TrimSpace(route.Provider), strings.TrimSpace(route.BaseURL)
	switch command := strings.TrimSpace(route.Command); {
	case command != "":
		// A program answers for the subagent: it must be on this computer, or no subagent starts. It answers as the provider named where
		// that is one that runs a program, which says what the program is called and how it signs in, else as any program that speaks the
		// protocol; a provider of another kind names nothing the program could answer as
		found, err := exec.LookPath(fsx.ExpandHome(command))
		if err != nil {
			return nil, &delegation.Refusal{Message: fmt.Sprintf("The program %s that answers for subagents is not on this computer, so no subagent "+
				"starts. Install it, or change Program under Subagents in /settings.", command)}
		}
		id, kind := "acp", "acp"
		if name != "" {
			if instance, ok := a.provider(a.config.In(p.profile), name); ok && instance.Spec.Mode == provider.ModeACP {
				id, kind = instance.ID, instance.Spec.Name
			}
		}
		p.fixed = &provider.Route{Provider: id, Spec: kind, Model: p.model, Mode: provider.ModeACP, Auth: provider.AuthOAuth, Command: found,
			Args: slices.Clone(route.Args)}
		p.pinned = true
	case base != "" && !nativeProviders[strings.ToLower(name)]:
		mode := strings.ToLower(strings.TrimSpace(route.APIMode))
		p.fixed = endpointRoute(base, strings.TrimSpace(route.Address), strings.TrimSpace(route.APIKey), mode, p.model)
		p.pinned = true
	case name != "":
		settings := a.config.In(p.profile)
		instance, ok := a.provider(settings, name)
		if !ok {
			return nil, &delegation.Refusal{Message: fmt.Sprintf("Cannot resolve delegation provider '%s': this profile has no provider of that name or kind. "+
				"Check that the provider is configured (API key set, valid provider name), or set Address and Key under Subagents in /settings for a "+
				"direct endpoint. Add it with /providers.", name)}
		}
		if _, err := a.credentials.Route(instance, cmp.Or(p.model, instance.Spec.DefaultModel)); err != nil {
			if instance.Spec.BaseURL == "" && !nativeProviders[strings.ToLower(instance.Spec.Name)] {
				return nil, &delegation.Refusal{Message: fmt.Sprintf("The subagent provider %s has no address, so no subagent starts. Check it in /providers, or set "+
					"Address under Subagents in /settings.", name)}
			}
			// A provider that is a program has no key to add: what stops it is what the refusal of its route says
			if instance.Spec.Mode == provider.ModeACP {
				return nil, &delegation.Refusal{Message: fmt.Sprintf("The subagent provider %s can't answer, so no subagent starts. %s", name,
					strs.Full(err.Error()))}
			}
			return nil, &delegation.Refusal{Message: fmt.Sprintf("The subagent provider %s has no API key. Add one in /providers.", name)}
		}
		p.provider, p.pinned = instance.ID, true
	}
	p.pinned = p.pinned || p.model != ""
	p.effort = strings.ToLower(strings.TrimSpace(route.ReasoningEffort))
	if p.effort != "" && !slices.Contains(provider.Efforts, p.effort) {
		log.Warn().Msgf("Unknown delegation.reasoning_effort '%s', inheriting parent level", p.effort)
		p.effort = ""
	}
	switch tier, speed := strings.TrimSpace(route.ServiceTier), strings.TrimSpace(route.Speed); {
	case tier != "":
		fields, err := a.tierFields(parent, p, tier)
		if err != nil {
			return nil, err
		}
		extra, p.tiered = withSpeed(extra, fields), true
	case speed != "":
		if fields, ok := a.askedSpeed(parent, p, speed); ok {
			extra, p.tiered = withSpeed(extra, fields), true
		}
	}
	if len(extra) > 0 {
		p.extra = extra
	}
	return p, nil
}

// Request fields of a task's speed tier on its route, refused for a word that names none or a tier the route does not offer
func (a *Agent) tierFields(parent *run, p *placement, word string) (map[string]any, error) {
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		return nil, &delegation.Refusal{Message: fmt.Sprintf("Unknown service_tier '%s'. Use normal, slow, fast, or ultrafast.", word)}
	}
	p.tier = tier
	if tier == "" {
		return nil, nil
	}
	fields, model, kind := a.placedTier(parent, p, tier)
	if len(fields) == 0 {
		return nil, &delegation.Refusal{Message: fmt.Sprintf("service_tier '%s' is not available for model '%s' on provider '%s'. Omit service_tier or "+
			"choose a model/provider that offers it.", word, cmp.Or(model, "None"), cmp.Or(cmp.Or(p.provider, kind), "None"))}
	}
	return fields, nil
}

// Request fields of the speed the route asks for where it names no service tier, such as Speed of the subagent settings: none at normal
// speed or where the model on the task's route has no such tier, which then runs at normal speed. Not ok for a word that names no speed,
// which leaves the subagent the speed of the chat that started it
func (a *Agent) askedSpeed(parent *run, p *placement, word string) (map[string]any, bool) {
	tier, err := provider.Tier(word)
	if err != nil || tier != "" && !provider.StaticTier(tier) {
		log.Warn().Msgf("Unknown delegation.service_tier '%s', subagents run at the speed of the chat that started them", word)
		return nil, false
	}
	if tier == "" {
		return nil, true
	}
	fields, _, _ := a.placedTier(parent, p, tier)
	if len(fields) > 0 {
		p.tier = tier
	}
	return fields, true
}

// Has the placement take the effort and the speed the call asks for over those of its route: an effort no model takes is left out, a
// speed whose tier the model on the route has none of runs at normal speed
func (a *Agent) tune(parent *run, p *placement, how delegating) {
	if effort := strings.ToLower(strings.TrimSpace(how.effort)); slices.Contains(provider.Efforts, effort) {
		p.effort = effort
	}
	if speed := strings.TrimSpace(how.speed); speed != "" {
		if fields, ok := a.askedSpeed(parent, p, speed); ok {
			p.extra, p.tiered = withSpeed(p.extra, fields), true
		}
	}
}

// Request fields of the tier on the task's route, nil where the model there has none; and that model and the kind of its provider
func (a *Agent) placedTier(parent *run, p *placement, tier string) (map[string]any, string, string) {
	model, kind, base := p.model, "", ""
	switch {
	case p.fixed != nil:
		kind, base = p.fixed.Spec, p.fixed.BaseURL
	default:
		instance, route, err := a.parentRoute(parent, p)
		if err == nil {
			kind, base, model = instance.Spec.Name, route.BaseURL, cmp.Or(model, route.Model)
		}
	}
	return speedFields(tier, model, kind, base), model, kind
}

// Instance and route the placement inherits from the parent, for a route naming no endpoint of its own
func (a *Agent) parentRoute(parent *run, p *placement) (provider.Instance, provider.Route, error) {
	if p.provider != "" {
		settings := a.config.In(p.profile)
		return a.routeFor(settings, p.provider, p.model)
	}
	return a.current(parent)
}

// Route of an endpoint of its own: its provider and request format told by its address, an explicit format winning; written is the address
// as its settings write it, every ${NAME} kept, which is what is shown of it, empty for one written as it reads
func endpointRoute(base, written, key, mode, model string) *provider.Route {
	lower := strings.ToLower(base)
	host := provider.Hostname(base)
	name, detected := "custom", provider.ModeForURL(base)
	switch {
	case host == "chatgpt.com" && strings.Contains(lower, "/backend-api/codex"):
		name, detected = "openai-codex", provider.ModeCodexResponses
	case host == "api.anthropic.com":
		name, detected = "anthropic", provider.ModeAnthropicMessages
	}
	if detected == "" {
		detected = provider.ModeChatCompletions
	}
	if provider.KnownMode(mode) {
		detected = provider.APIMode(mode)
	}
	route := &provider.Route{Provider: name, Spec: name, Model: model, BaseURL: strings.TrimRight(base, "/"), APIKey: key, Mode: detected,
		Auth: provider.AuthAPIKey, Address: provider.Written{As: strings.TrimRight(written, "/"), Read: strings.TrimRight(base, "/")}}
	if key == "" {
		route.Auth = provider.AuthNone
	}
	return route
}
