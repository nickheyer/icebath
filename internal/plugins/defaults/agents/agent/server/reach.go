package server

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What hears of each pick of a model a person made, such as what measures the agent
type Switched struct {
	Profile string
	// How far it reached: session, global or once
	Reach string
}

// Reach of a pick that names none in the session's profile: the profile's where Save model switches is on or where the profile has no
// model and no provider yet, otherwise the session's
func (a *Agent) reachOf(r *run) string {
	profile := a.config.In(r.profileName())
	unset := profile.GetString(agentconfig.Provider) == "" && profile.GetString(agentconfig.Model) == ""
	return reach.Default(profile.GetBool(agentconfig.SaveSwitches), unset)
}

// The context of a pick that reaches as far as the reach, which the guards of the models host weigh it by
func reaching(ctx context.Context, to string) context.Context {
	how, _ := ctx.Value(pickingKey{}).(picking)
	how.reach = to
	return context.WithValue(ctx, pickingKey{}, how)
}

// Switches the session's model as far as the reach says, the reach of the profile's settings for none: the session's, the profile's (new
// sessions and this session, a confirmed pick counting as accepted for good), or the user's next reply alone, after which the session goes
// back to the model, provider and effort it held. The effort the pick comes with reaches as far, none leaving the effort as it is. Every reach is
// weighed by the guards of the models host first, a pick for one reply as much as any. The note the control gives: what changed and how
// far, what the guards had to say, and the summary the next message runs first where the new model's window can't hold what the session holds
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
	// The route the pick lands on, for the summary its window may ask for
	settings := a.ownSettings(r)
	named, _ := values[agentconfig.Provider].(string)
	picked, _ := values[agentconfig.Model].(string)
	_, route, routeErr := a.routeModelBy(settings, named, settings.GetString(agentconfig.Provider), picked, a.viewing(r))
	before := a.modelWords(r)
	_, was, _ := a.routeBy(r, settings, a.viewing(r))
	change := reach.Pick(to, values, agentconfig.ModelOnce)
	if to == reach.Global && len(change.Profile) > 0 {
		// The provider and the model of the pick are one choice, written in one write so no session reads one without the other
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
	// A run's pick is no user's. A pick for one reply tells the model as that reply takes it up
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
		said = "Your next message is answered by " + a.pickedWords(r) + " alone. This session goes back to " + before + " after that reply."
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

// Asks in a chat app how far the pick of the model reaches, the session, the profile or the next reply alone, the profile's default reach
// first, and switches as far as the user picked. Switches for the default reach where the question can't be asked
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

// Where the model of a session comes from, as its state says it
const (
	// Picked for the reply running alone
	modelOnce = "once"
	// The session's own
	modelChat = "chat"
	// The model of new sessions of the profile
	modelProfile = "profile"
)

// Where the model of the session comes from, and the model a pick for the user's next reply alone waits with, empty for none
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

// A model picked for one reply in a session the agent holds open: the reply running answers with it, or the user's next will
type Picked struct {
	Session, Model string
	Running        bool
}

// Models picked for one reply in the sessions of the profile the agent holds open, by session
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

// The route a pick for the next reply alone lands on: the session's own settings with the pick over them
func (a *Agent) onceRoute(r *run, kept reach.Kept) (provider.Instance, provider.Route, error) {
	r.mu.Lock()
	merged := r.overrides.Merge(kept.Values, nil)
	r.mu.Unlock()
	return a.routeBy(r, a.config.In(r.profileName()).With(merged.Layer()), a.viewing(r))
}

// The model a pick for the next reply alone waits with, as a row says it, the session's own model for none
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

// What the session's next message runs first when the model it moves to can't hold what the session holds now, alpha's warning: the window
// shrinking, what the session holds and where the new model summarizes. Empty where it can, where compression is held off, or where nothing
// is known of the windows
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

// Tells the model with the next message that the session moved to another model, in alpha's words, a model for the next reply alone said so;
// nothing where the model stayed or either is not known
func (a *Agent) noteSwitch(r *run, from provider.Route, once bool) {
	instance, to, err := a.routeBy(r, a.ownSettings(r), a.viewing(r))
	if err != nil || from.Model == "" || to.Model == "" || from.Model == to.Model && from.Provider == to.Provider {
		return
	}
	// The wires forget what they learned of the session on the route it left
	a.transports.Moved(r.sessionID())
	scope := ""
	if once {
		scope = "This override applies to the next turn only. "
	}
	a.noteNext(r.sessionID(), fmt.Sprintf("[Note: model was just switched from %s to %s via %s. %sAdjust your self-identification accordingly.]",
		from.Model, to.Model, instance.Label(), scope))
}

// Tells what hears of it that a user picked a model as far as the reach
func (a *Agent) switched(r *run, to string) {
	a.hearing.mu.Lock()
	tell := a.hearing.switched
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Switched{Profile: r.profileName(), Reach: to})
	}
}

// Hands over what hears of each pick of a model a person made, such as what measures the agent
func (a *Agent) Switching(tell func(Switched)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.switched = tell
}
