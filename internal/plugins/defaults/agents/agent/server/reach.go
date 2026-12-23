package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Switched reports a model switch event to listeners.
type Switched struct {
	Profile string
	// Scope: session, global, or once.
	Reach string
}

// reachOf returns the default switch scope for r's profile.
func (a *Agent) reachOf(r *run) string {
	profile := a.config.In(r.profileName())
	unset := profile.GetString(agentconfig.Provider) == "" && profile.GetString(agentconfig.Model) == ""
	return reach.Default(profile.GetBool(agentconfig.SaveSwitches), unset)
}

// reaching attaches the switch scope to ctx for model-host validation.
func reaching(ctx context.Context, to string) context.Context {
	how, _ := ctx.Value(pickingKey{}).(picking)
	how.reach = to
	return context.WithValue(ctx, pickingKey{}, how)
}

// SwitchModel updates the model and optional effort at the requested or default scope and returns a status summary.
func (a *Agent) SwitchModel(ctx context.Context, id, name, model, effort, to string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	if to == "" {
		to = a.reachOf(r)
	}
	switch to {
	case reach.Session, reach.Global, reach.Once:
	default:
		return "", fmt.Errorf("A model's scope is the session, the profile or only the next reply, not %s.", to)
	}
	if effort != "" {
		if effort, err = effortValue(effort); err != nil {
			return "", err
		}
	}
	values, note, err := a.modelValues(ctx, r, name, model)
	if err != nil {
		return "", err
	}
	warned, err := a.vetPick(reaching(ctx, to), r, values)
	if err != nil {
		return "", err
	}
	if effort != "" {
		values[agentconfig.ReasoningEffort] = effort
	}
	// Resolve the target route to check whether the new model requires compaction.
	settings := a.ownSettings(r)
	named, _ := values[agentconfig.Provider].(string)
	picked, _ := values[agentconfig.Model].(string)
	_, route, routeErr := a.routeModelBy(settings, named, settings.GetString(agentconfig.Provider), picked, a.viewing(r))
	before := a.modelWords(r)
	_, was, _ := a.routeBy(r, settings, a.viewing(r))
	change := reach.Pick(to, values, agentconfig.ModelOnce)
	if to == reach.Global && len(change.Profile) > 0 {
		if err := a.profileWrites(r); err != nil {
			return "", err
		}
		// Persist provider and model atomically so readers never see a partial change.
		kept := map[string]any{}
		for key, value := range change.Profile {
			if value == nil {
				value = ""
			}
			kept[key] = value
		}
		if err := a.config.In(r.profileName()).SetAll(kept); err != nil {
			return "", err
		}
	}
	if err := a.keepOwn(ctx, r, change.Own); err != nil {
		return "", err
	}
	// Skip switch notifications for internal runs (one-reply overrides notify when consumed).
	if how, _ := ctx.Value(pickingKey{}).(picking); !how.run {
		a.switched(r, to)
	}
	if to != reach.Once {
		a.noteSwitch(r, was, false)
	}
	var said string
	switch to {
	case reach.Global:
		said = "Model is now " + a.modelWords(r) + " in this session and in new sessions for the profile."
	case reach.Once:
		said = "Your next message will use " + a.pickedWords(r) + " only. This session returns to " + before + " after that reply."
	default:
		said = "Model is now " + a.modelWords(r) + " in this session."
	}
	if effort != "" {
		said += " Reasoning effort " + effortWords(effort) + " goes with it."
	}
	shrinking := ""
	if routeErr == nil {
		shrinking = a.shrinks(ctx, r, settings, route)
	}
	for _, more := range []string{note, shrinking, warned} {
		if more != "" {
			said += " " + more
		}
	}
	return said, nil
}

// pickReach prompts interactively for switch scope, falling back to the default scope if a question is pending.
func (a *Agent) pickReach(ctx context.Context, r *run, name, model string) (string, error) {
	first := a.reachOf(r)
	offers := []offer{{label: "This session", value: reach.Session}, {label: "New sessions and this one", value: reach.Global},
		{label: "The next reply only", value: reach.Once}}
	for i, o := range offers {
		if o.value == first {
			offers[0], offers[i] = offers[i], offers[0]
		}
	}
	if !a.choose(r, "Where should "+model+" answer?", offers, func(ctx context.Context, to string) (string, error) {
		return a.SwitchModel(ctx, r.sessionID(), name, model, "", to)
	}) {
		return a.SwitchModel(ctx, r.sessionID(), name, model, "", first)
	}
	return "", nil
}

// Source of the session's active model.
const (
	// One-reply override.
	modelOnce = "once"
	// Session-level override.
	modelChat = "chat"
	// Profile default.
	modelProfile = "profile"
)

// modelReach returns the source of the session's model and any pending one-reply override model.
func (a *Agent) modelReach(r *run) (string, string) {
	kept, ok := a.onceOf(r)
	if ok && kept.Taken {
		return modelOnce, ""
	}
	from := modelProfile
	if _, held := r.own()[agentconfig.Model]; held {
		from = modelChat
	}
	if !ok {
		return from, ""
	}
	_, route, err := a.onceRoute(r, kept)
	if err != nil {
		return from, ""
	}
	return from, route.Model
}

// Picked describes an active or pending one-reply model override in an open session.
type Picked struct {
	Session, Model string
	Running        bool
}

// Onces returns active or pending one-reply model overrides for open sessions in profile.
func (a *Agent) Onces(profile string) []Picked {
	var out []Picked
	for _, r := range a.held() {
		if r.profileName() != profile {
			continue
		}
		kept, ok := a.onceOf(r)
		if !ok {
			continue
		}
		picked := Picked{Session: r.sessionID(), Running: kept.Taken}
		if kept.Taken {
			_, route, _ := a.routeBy(r, a.ownSettings(r), a.viewing(r))
			picked.Model = route.Model
		} else if _, route, err := a.onceRoute(r, kept); err == nil {
			picked.Model = route.Model
		}
		out = append(out, picked)
	}
	slices.SortFunc(out, func(x, y Picked) int { return strings.Compare(x.Session, y.Session) })
	return out
}

// onceRoute resolves the provider and route for a pending one-reply override.
func (a *Agent) onceRoute(r *run, kept reach.Kept) (provider.Instance, provider.Route, error) {
	r.mu.Lock()
	merged := r.overrides.Merge(kept.Values, nil)
	r.mu.Unlock()
	return a.routeBy(r, a.config.In(r.profileName()).With(merged.Layer()), a.viewing(r))
}

// pickedWords formats the pending one-reply override model for display.
func (a *Agent) pickedWords(r *run) string {
	kept, ok := a.onceOf(r)
	if !ok {
		return a.modelWords(r)
	}
	instance, route, err := a.onceRoute(r, kept)
	switch {
	case err != nil && instance.ID == "":
		return "no model"
	case route.Model == "":
		return instance.Label() + "'s default model"
	}
	return route.Model + " · " + instance.Label()
}

// shrinks warns when the target model's smaller context window will trigger immediate compaction on the next turn.
func (a *Agent) shrinks(ctx context.Context, r *run, settings *config.Config, route provider.Route) string {
	if a.contexts == nil {
		return ""
	}
	engine := a.contexts.Engine(r.sessionID())
	if engine == nil {
		return ""
	}
	status := engine.Status()
	held, _, _, _ := a.dial(r)
	window := a.window(ctx, settings, route)
	if held <= 0 || window <= 0 || status.Percent <= 0 || status.Blocked != "" {
		return ""
	}
	threshold := int(float64(window) * status.Percent)
	if held < threshold {
		return ""
	}
	text := ""
	if status.Window > 0 && window < status.Window {
		text = fmt.Sprintf("The context window shrinks from %s to %s tokens. ", strs.Thousands(status.Window), strs.Thousands(window))
	}
	return text + fmt.Sprintf("This session holds about %s tokens and %s summarizes from about %s, so your next message summarizes older "+
		"messages before the model replies.", strs.Thousands(held), route.Model, strs.Thousands(threshold))
}

// noteSwitch queues a model-change notice for the next turn when the model or provider changes.
func (a *Agent) noteSwitch(r *run, from provider.Route, once bool) {
	instance, to, err := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	if err != nil || from.Model == "" || to.Model == "" || from.Model == to.Model && from.Provider == to.Provider {
		return
	}
	// Clear transport state associated with the previous route.
	a.transports.Moved(r.sessionID())
	scope := ""
	if once {
		scope = "This override applies to the next turn only. "
	}
	a.noteNext(r.sessionID(), fmt.Sprintf("[Note: model was just switched from %s to %s via %s. %sAdjust your self-identification accordingly.]",
		from.Model, to.Model, instance.Label(), scope))
}

// switched notifies the registered model-switch listener.
func (a *Agent) switched(r *run, to string) {
	a.hearing.mu.Lock()
	tell := a.hearing.switched
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Switched{Profile: r.profileName(), Reach: to})
	}
}

// Switching registers a listener for model-switch events.
func (a *Agent) Switching(tell func(Switched)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.switched = tell
}
