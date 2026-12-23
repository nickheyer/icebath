package server

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// speechInterrupted notifies the model when a voice turn follows an interrupted spoken reply.
const speechInterrupted = "[Note: the user interrupted your previous spoken reply before it finished.]"

// speechHeard opens the note that also tells the model what the user had heard of the reply they cut off: the words follow it, then
// speechHeardEnd.
const (
	speechHeard    = "[Note: the user interrupted your previous spoken reply before it finished. They had heard this much of it: “"
	speechHeardEnd = "”]"
)

// heardMost bounds how much of the heard reply the note carries: the words heard last are kept.
const heardMost = 4000

// bargeNote returns the note a message sent after the user cut off a spoken reply opens with, naming what they had heard of it when
// heard is not empty.
func bargeNote(heard string) string {
	heard = strings.ReplaceAll(strs.Line(heard), speechHeardEnd, "”")
	if heard == "" {
		return speechInterrupted
	}
	if runes := []rune(heard); len(runes) > heardMost {
		heard = "..." + string(runes[len(runes)-heardMost:])
	}
	return speechHeard + heard + speechHeardEnd
}

// cutBarge returns text without the barge-in note and the blank line it opens with, and whether it opened with one.
func cutBarge(text string) (string, bool) {
	if rest, ok := strings.CutPrefix(text, speechInterrupted+"\n\n"); ok {
		return rest, true
	}
	if rest, ok := strings.CutPrefix(text, speechHeard); ok {
		if _, after, found := strings.Cut(rest, speechHeardEnd+"\n\n"); found {
			return after, true
		}
	}
	return text, false
}

// cutBy marks the session's next message as sent after the user cut off a spoken reply when message says it was, keeping the words
// they had heard. Requires r.mu.
func (r *run) cutBy(message writing) {
	if !message.interrupted {
		return
	}
	r.cut = true
	if message.cutHeard != "" {
		r.heard = message.cutHeard
	}
}

// floorEffort is the minimum reasoning effort substituted when disabling reasoning is unsupported.
const floorEffort = "low"

// voiceTurn holds the temporary route, effort, and saved failover state for a voice-mode turn.
type voiceTurn struct {
	instance provider.Instance
	route    provider.Route
	effort   string
	bound    bool
	prior    *failover
}

// said builds a queued message, prepending the barge-in note if the previous spoken reply was cut off (caller holds r.mu).
func (r *run) said(text string, voice bool) queued {
	q := queued{text: text, voice: voice}
	if r.cut {
		q.text, q.display = bargeNote(r.heard)+"\n\n"+text, text
		r.cut, r.heard = false, ""
	}
	return q
}

// voiced returns q with the live voice note and the spoken exchange before the model's text when a live voice session delegated it.
// The display keeps the words the user said, so the stored message and the prompt prefix are untouched. A note that the user cut off
// the previous spoken reply stays first, as the barge-in comes before the delegation it interrupted.
func (q queued) voiced() queued {
	if !q.live {
		return q
	}
	q.display = cmp.Or(q.display, q.text)
	cut, text := "", q.text
	if rest, ok := cutBarge(text); ok {
		cut, text = strings.TrimSuffix(text, rest), rest
	}
	q.text = cut + speech.LiveTurnNote(q.spoken) + "\n\n" + text
	return q
}

// routeTask returns the VoiceChat auxiliary task name while a voice-mode override is active.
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

// voiceTarget resolves the configured voice-mode provider and model if distinct from live.
func (a *Agent) voiceTarget(ctx context.Context, settings *config.Config, aux *auxiliary.Client, live provider.Route) (string, string, bool, bool) {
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
		model = aux.Helper(ctx, name)
	}
	if name == "" || model == "" || name == live.Provider && model == live.Model {
		return "", "", false, false
	}
	return name, model, auto, true
}

// voiceRoute resolves the provider instance and route for the voice-mode target and enforces unattended safeguards.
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
	// Evaluate model safeguards against the voice-mode target.
	return instance, route, a.models.Host().Unattended(ctx, settings, route, live.Model)
}

// speakTurn binds the temporary voice-mode route and reasoning effort for the turn, falling back to live with a warning if invalid or too long.
func (a *Agent) speakTurn(ctx context.Context, r *run, settings *config.Config, aux *auxiliary.Client, live provider.Route,
	measure func(provider.Route) int) {
	turn := &voiceTurn{}
	if name, model, auto, ok := a.voiceTarget(ctx, settings, aux, live); ok {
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
		// Start failover tracking fresh from the voice route while preserving prior session failover state.
		turn.prior = r.failover
		r.failover = r.failover.fresh()
	}
	r.voice = turn
	r.mu.Unlock()
}

// voiceFloor returns "none" if the route can turn reasoning off, or its lowest supported effort otherwise.
func (a *Agent) voiceFloor(ctx context.Context, settings *config.Config, route provider.Route) string {
	facts := a.facts(ctx, settings, route)
	fields := provider.ReasoningFieldsOf(route.Mode)
	if !facts.TurnsOff(fields) {
		return weakest(facts, fields)
	}
	return "none"
}

// voiceFits reports whether the current session tokens stay below route's context compression threshold.
func (a *Agent) voiceFits(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route, aux *auxiliary.Client,
	measure func(provider.Route) int) bool {
	engine := a.engine(r, a.contextEnv(ctx, r, settings, instance, route, aux))
	if engine == nil {
		return true
	}
	limit := engine.Status().Threshold
	return limit <= 0 || measure(route) < limit
}

// warnVoice logs an unusable voice-mode target and notifies the user at most once per session.
func (a *Agent) warnVoice(r *run, name, model string, live provider.Route, reason string) {
	log.Warn().Msgf("auxiliary.%s route %s/%s not used: %s. The voice turn runs on %s/%s", speechconfig.VoiceChat, name, model, reason,
		live.Provider, live.Model)
	title := a.providerTitle(a.settings(r), name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.warnedVoice {
		return
	}
	r.warnedVoice = true
	a.warned(r, fmt.Sprintf("The voice mode model %s on %s can't be used, so what you say is answered by %s. %s Check its model "+
		"with /settings voice mode.", model, title, live.Model, strs.Full(reason)))
}

// endVoice restores the session's main route, failover chain, and reasoning effort after a voice turn.
func (a *Agent) endVoice(r *run) {
	r.mu.Lock()
	v := r.voice
	r.voice = nil
	if v != nil && v.bound {
		r.failover = v.prior
	}
	r.mu.Unlock()
	if v != nil {
		a.changed(r)
	}
}

// own returns the session's underlying primary route and effort, ignoring active per-turn overrides (voice, mixture, or wants).
func (a *Agent) own(r *run) (provider.Route, string) {
	return a.ownBy(r, a.viewing(r))
}

// ownBy returns the session's underlying primary route and effort using read for route lookup.
func (a *Agent) ownBy(r *run, read routing) (provider.Route, string) {
	effort := a.ownEffort(r)
	r.mu.Lock()
	v, mix, w := r.voice, r.mix, r.wants
	routed := w != nil && w.routed
	bound := routed || mix != nil || v != nil && v.bound
	// Unwrap nested per-turn overrides in bind order (wants -> mixture -> voice) to find the underlying failover state.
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
