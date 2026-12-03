package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Told the model before a message that follows a spoken reply the person talked over
const speechInterrupted = "[Note: the user interrupted your previous spoken reply before it finished.]"

// Weakest effort every reasoning wire takes, sent in place of off to a route that cannot switch reasoning off
const floorEffort = "low"

// Route and effort of a turn the person spoke. While the voice mode model runs it, the session's fallback state is set aside and put back as
// the turn ends, so nothing the voice mode model met outlives the turn
type voiceTurn struct {
	instance provider.Instance
	route    provider.Route
	effort   string
	bound    bool
	prior    *failover
	refused  refusals
}

// Message queued for a turn, the model told first when the person cut a spoken reply off; the lock held
func (r *run) said(text string, voice bool) queued {
	q := queued{text: text, voice: voice}
	if r.cut {
		r.cut = false
		q.text, q.display = speechInterrupted+"\n\n"+text, text
	}
	return q
}

// Task the session's model calls are kept under: the voice mode helper's while its model runs a turn the person spoke, else none
func (r *run) routeTask() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.voice != nil && r.voice.bound {
		return speechconfig.VoiceChat
	}
	return ""
}

func voiceKey(name string) string {
	return auxiliaryconfig.Key + "." + speechconfig.VoiceChat + "." + name
}

// Provider by its id and model the voice mode helper names for the turn, false when it follows the model the session runs on: automatic
// or the session's provider with a model is that model on the session's provider; a provider with no model takes its model for side jobs
func (a *Agent) voiceTarget(settings *config.Config, aux *auxiliary.Client, live provider.Route) (string, string, bool, bool) {
	name := strings.TrimSpace(settings.GetString(voiceKey(auxiliaryconfig.Provider)))
	model := strings.TrimSpace(settings.GetString(voiceKey(auxiliaryconfig.Model)))
	auto := false
	switch name {
	case "", auxiliaryconfig.Auto, auxiliaryconfig.Main:
		if model == "" {
			return "", "", false, false
		}
		name, auto = live.Provider, true
	}
	if model == "" && aux != nil {
		model = aux.Helper(name)
	}
	if name == "" || model == "" || name == live.Provider && model == live.Model {
		return "", "", false, false
	}
	return name, model, auto, true
}

// Instance and route of the voice mode helper's entry through the one resolver: the model on the provider named, a model shortcut landing
// where it says, on the account the session is on there
func (a *Agent) voiceRoute(ctx context.Context, r *run, settings *config.Config, name, model string, auto bool, live provider.Route) (provider.Instance,
	provider.Route, error) {
	explicit := name
	if auto {
		explicit = ""
	}
	instance, route, err := a.routeModelBy(settings, explicit, live.Provider, model, a.requesting(ctx, r))
	if err != nil {
		return instance, route, err
	}
	// Model guards judge the voice mode model as they judge any model the settings pick
	return instance, route, a.models.Host().Unattended(ctx, settings, route, live.Model)
}

// Binds the voice mode route and effort for the turn: the helper's entry when it names one other than the model the session runs on, it
// resolves and the session stays under the point its context engine compresses at on it, else the session's own with the person told
// once why; the helper's effort, off lifted to the weakest effort where the route cannot switch reasoning off
func (a *Agent) speakTurn(ctx context.Context, r *run, settings *config.Config, aux *auxiliary.Client, live provider.Route,
	measure func(provider.Route) int) {
	turn := &voiceTurn{}
	if name, model, auto, ok := a.voiceTarget(settings, aux, live); ok {
		instance, route, err := a.voiceRoute(ctx, r, settings, name, model, auto, live)
		reason := ""
		switch {
		case err != nil:
			reason = strings.SplitN(err.Error(), "\n", 2)[0]
		case !a.voiceFits(ctx, r, settings, instance, route, aux, measure):
			reason = "this session is too long for it"
		}
		if reason != "" {
			a.warnVoice(r, name, model, live, reason)
		} else {
			turn.instance, turn.route, turn.bound = instance, route, true
			log.Info().Msgf("Voice turn routed to %s (%s)", route.Model, route.Provider)
		}
	}
	effort := strings.ToLower(strings.TrimSpace(settings.GetString(voiceKey(auxiliaryconfig.ReasoningEffort))))
	if task, ok := a.auxiliary.Task(speechconfig.VoiceChat); ok && effort == "" {
		effort = task.Effort
	}
	if provider.Rung(effort) < 0 {
		effort = ""
	}
	if effort == "none" {
		active := live
		if turn.bound {
			active = turn.route
		}
		effort = a.voiceFloor(ctx, settings, active)
	}
	turn.effort = effort
	if !turn.bound && turn.effort == "" {
		return
	}
	r.mu.Lock()
	if turn.bound {
		// A failure of the voice mode model walks the chain from where the session stands, and what the session's route turned down of
		// reasoning is not the voice mode model's
		turn.prior, turn.refused = r.failover, r.refused
		r.failover = r.failover.fresh()
		r.refused = refusals{}
	}
	r.voice = turn
	r.mu.Unlock()
}

// Effort a turn asking for no reasoning sends on the route: the weakest effort where its model cannot switch reasoning off, as calls learned
// or its listing says, or a Responses route's weakest one; off where it can
func (a *Agent) voiceFloor(ctx context.Context, settings *config.Config, route provider.Route) string {
	thinking, known := a.models.Host().Thinking(ctx, settings, route)
	host := provider.Hostname(route.BaseURL)
	switch {
	case a.auxiliary.Floored(settings.Profile(), route), known && thinking.Mandatory,
		route.Mode == provider.ModeAnthropicMessages && provider.MandatoryThinking(route.Model):
		return floorEffort
	case route.Mode == provider.ModeCodexResponses && host != "api.x.ai":
		return provider.ClampEffort("none", provider.ResponsesEfforts(route.Model, host == "api.openai.com"), nil)
	}
	return "none"
}

// Whether the session stays under the point the session's context engine compresses at once it is bound to the route
func (a *Agent) voiceFits(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route, aux *auxiliary.Client,
	measure func(provider.Route) int) bool {
	engine := a.engine(r, a.contextEnv(ctx, r, settings, instance, route, aux))
	if engine == nil {
		return true
	}
	limit := engine.Status().Threshold
	return limit <= 0 || measure(route) < limit
}

// Logs a voice mode route that went unused, and tells the person once a session
func (a *Agent) warnVoice(r *run, name, model string, live provider.Route, reason string) {
	log.Warn().Msgf("auxiliary.%s route %s/%s not used: %s; the voice turn runs on %s/%s", speechconfig.VoiceChat, name, model, reason,
		live.Provider, live.Model)
	title := a.providerTitle(a.settings(r), name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warnedVoice {
		return
	}
	r.warnedVoice = true
	a.notify(r, fmt.Sprintf("⚠ The voice mode model %s on %s can't be used, so what you say is answered by %s. %s Check its model "+
		"with /settings voice mode.", model, title, live.Model, strs.Full(reason)))
}

// Puts the session's own route, fallback state, effort and what its route refused of reasoning back after a turn the person spoke; the
// voice mode model found unable to switch reasoning off is remembered, so later calls to it send the weakest effort at once
func (a *Agent) endVoice(r *run) {
	settings := a.settings(r)
	r.mu.Lock()
	v := r.voice
	r.voice = nil
	floored := false
	if v != nil && v.bound {
		floored = r.refused.floor
		r.failover, r.refused = v.prior, v.refused
	}
	r.mu.Unlock()
	if floored {
		a.auxiliary.Floor(settings.Profile(), v.route)
	}
	if v != nil {
		a.changed(r)
	}
}

// Route and effort the session reports and keeps as its own: those it runs on, and through a turn the voice mode model, the acting model of
// a mixture or the model a run asks for runs, the route and effort it had before
func (a *Agent) own(r *run) (provider.Route, string) {
	return a.ownBy(r, a.viewing(r))
}

// Route and effort the session reports and keeps as its own, as own gives them, the account of its own route read as the routing reads it
func (a *Agent) ownBy(r *run, read routing) (provider.Route, string) {
	effort := a.ownEffort(r)
	r.mu.Lock()
	v, mix, w := r.voice, r.mix, r.wants
	routed := w != nil && w.routed
	bound := routed || mix != nil || v != nil && v.bound
	// The fallback the session stood on before the turn set it aside: a run's first, as it binds before the turn starts, then a mixture's,
	// as it binds before the voice mode model
	var set *failover
	switch {
	case routed:
		set = w.prior
	case mix != nil:
		set = mix.prior
	case v != nil && v.bound:
		set = v.prior
	}
	r.mu.Unlock()
	switch {
	case !bound:
		_, route, _ := a.currentBy(r, read)
		return route, effort
	case set != nil && set.active.Model != "":
		return set.active, effort
	}
	_, route, _ := a.routeBy(r, a.ownSettings(r), read)
	return route, effort
}
