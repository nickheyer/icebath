package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

const (
	// pickQuestion is the question ID used for single-select interactive prompts.
	pickQuestion = "pick"
	// resetPick is the option value that resets a session setting to profile defaults.
	resetPick = "reset"
)

// offer pairs a user-visible option label with its command value.
type offer struct {
	label, value string
}

// marked appends the words "In use" to label when now is true.
func marked(label string, now bool) string {
	if now {
		return label + " · In use"
	}
	return label
}

// choose presents offers as a single-choice question and invokes then with the selected value (or raw text if free-form).
// Returns false if a question is already pending.
func (a *Agent) choose(r *run, text string, offers []offer, then func(ctx context.Context, value string) (string, error)) bool {
	labels := make([]string, len(offers))
	for i, o := range offers {
		labels[i] = o.label
	}
	set := &agentv1.Questions{Id: rand.Text(), Answers: map[string]*agentv1.Answer{},
		Questions: []*agentv1.Question{{Id: pickQuestion, Text: text, Choices: labels, Closed: true}}}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.questions != nil {
		return false
	}
	r.questions, r.settled = set, nil
	r.picked = func(ctx context.Context, answer string) (string, error) {
		for _, o := range offers {
			if o.label == answer {
				return then(ctx, o.value)
			}
		}
		return then(ctx, answer)
	}
	r.publish(questionsEvent(set))
	return true
}

// pickedAnswer resolves an active interactive command question and runs its callback asynchronously (r.mu held).
func (a *Agent) pickedAnswer(ctx context.Context, r *run, values []string) {
	picked := r.picked
	reason := withdrawnAnswered
	if len(values) == 0 {
		reason = withdrawnCancelled
	}
	r.publish(withdrawnEvent(r.questions.GetId(), promptQuestions, reason))
	r.unask()
	r.publish(questionsEvent(&agentv1.Questions{}))
	if len(values) == 0 {
		return
	}
	answered, _ := lang.Spoken(ctx)
	a.aside(func() {
		work := a.speaking(lang.With(a.ctx, answered), r)
		note, err := picked(work, values[0])
		if err != nil {
			note = refused(work, err)
		}
		if note == "" {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		a.notify(r, note)
	})
}

// PickModel prompts interactively for provider and model selection, falling back to ModelNow when unavailable or busy.
func (a *Agent) PickModel(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	var ready []provider.Instance
	for _, instance := range a.providers.Instances(settings) {
		if _, err := a.credentials.View(instance, "", "", a.transports.Factories()); err == nil {
			ready = append(ready, instance)
		}
	}
	current, route, _ := a.routeBy(r, settings, a.viewing(r))
	// Mark the active model only within its own provider's list.
	now := func(instance provider.Instance) string {
		if instance.ID != current.ID {
			return ""
		}
		return route.Model
	}
	switch len(ready) {
	case 0:
		return a.ModelNow(ctx, id)
	case 1:
		if _, asked := a.pickModel(ctx, r, ready[0], now(ready[0])); asked {
			return "", nil
		}
		return a.ModelNow(ctx, id)
	}
	offers := make([]offer, len(ready))
	for i, instance := range ready {
		offers[i] = offer{label: marked(instance.Label(), instance.ID == current.ID), value: instance.ID}
	}
	text := "Pick the provider for this session, then one of its models."
	if route.Model != "" {
		text = fmt.Sprintf("This session uses `%s` · %s. Pick the provider to use, then one of its models.",
			a.shownRoute(r, current, route), a.providerTitle(settings, route.Provider))
	}
	if !a.choose(r, text, offers, func(ctx context.Context, value string) (string, error) {
		instance, ok := a.providers.Instance(a.settings(r), value)
		if !ok {
			return "", fmt.Errorf("%s is no longer in the profile. Type /model to pick another.", value)
		}
		note, _ := a.pickModel(ctx, r, instance, now(instance))
		return note, nil
	}) {
		return a.ModelNow(ctx, id)
	}
	return "", nil
}

// pickModel prompts for a model from instance and then asks for scope.
func (a *Agent) pickModel(ctx context.Context, r *run, instance provider.Instance, now string) (string, bool) {
	settings := a.settings(r)
	// Use configured models for the provider, or fall back to its catalog.
	ids, labels := instance.Models, instance.Listed
	if len(ids) == 0 {
		if route, err := a.viewing(r).Route(instance, ""); err == nil {
			ids = a.models.Host().Catalog(ctx, settings, route, false).IDs
			labels = ids
		}
	}
	if len(ids) == 0 {
		return fmt.Sprintf("%s has no model list. Type /model with a model name and --provider %s.", instance.Label(),
			instance.ID), false
	}
	offers := make([]offer, 0, len(ids))
	for i, model := range ids {
		label := model
		if i < len(labels) {
			label = labels[i]
		}
		offers = append(offers, offer{label: marked(label, model == now), value: model})
	}
	text := "Pick the " + instance.Label() + " model for this session."
	asked := a.choose(r, text, offers, func(ctx context.Context, value string) (string, error) {
		// Prompt for scope before applying the selected model.
		return a.pickReach(ctx, r, instance.ID, value)
	})
	if !asked {
		return "Answer the pending question in this session first, then run /model again.", false
	}
	return "", true
}

// PickEffort prompts interactively for reasoning effort, falling back to EffortNow if busy.
func (a *Agent) PickEffort(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	now := a.ownEffort(r)
	var offers []offer
	for _, level := range provider.EffortChoices() {
		offers = append(offers, offer{label: marked(level.Title, level.Value == now), value: level.Value})
	}
	offers = append(offers, offer{label: marked("Reset", now == ""), value: resetPick},
		offer{label: "This model in every session...", value: modelPick})
	text := "Reasoning effort is " + a.shownEffort(r) + " in this session. Pick how hard the model thinks."
	if !a.choose(r, text, offers, func(ctx context.Context, value string) (string, error) {
		if value == modelPick {
			return a.pickModelEffort(r), nil
		}
		return a.SetEffort(ctx, r.sessionID(), value, value == resetPick)
	}) {
		return a.EffortNow(id)
	}
	return "", nil
}

// modelPick selects per-model default effort across all profile sessions.
const modelPick = ":model"

// pickModelEffort prompts for the reasoning effort of the active model across all profile sessions.
func (a *Agent) pickModelEffort(r *run) string {
	model, now := a.effortModel(r, false), a.modelEffort(r)
	if model == "" {
		return "This session has no model yet, so its reasoning effort can't be set. Pick a model with /model."
	}
	var offers []offer
	for _, level := range provider.LadderOptions() {
		offers = append(offers, offer{label: marked(level.Title, level.Value == now), value: level.Value})
	}
	offers = append(offers, offer{label: marked("Reset", now == ""), value: resetPick})
	if !a.choose(r, "Pick the reasoning effort for "+model+" in every session for the profile.", offers, func(ctx context.Context, value string) (string, error) {
		return a.SetModelEffort(ctx, r.sessionID(), value, value == resetPick)
	}) {
		return "Answer the pending question in this session first, then run /reasoning --model with a level."
	}
	return ""
}

// PickSpeed prompts interactively for model speed, falling back to SpeedNow when unavailable or busy.
func (a *Agent) PickSpeed(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	now, _ := a.speedOf(r)
	var offers []offer
	for _, speed := range provider.SpeedChoices() {
		if speed.Value == provider.SpeedNormal || a.offers(r, speed.Value) {
			offers = append(offers, offer{label: marked(speed.Title, speed.Value == now), value: speed.Value})
		}
	}
	if len(offers) < 2 {
		return a.SpeedNow(id)
	}
	offers = append(offers, offer{label: "Reset", value: resetPick})
	if !a.choose(r, "This session runs at "+now+" speed. Pick how fast the model answers.", offers,
		func(ctx context.Context, value string) (string, error) {
			return a.SetSpeed(ctx, r.sessionID(), value, value == resetPick)
		}) {
		return a.SpeedNow(id)
	}
	return "", nil
}

// PickPersonality prompts interactively for the profile's personality setting.
func (a *Agent) PickPersonality(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	now := strings.ToLower(strings.TrimSpace(settings.GetString(agentconfig.Personality)))
	offers := []offer{{label: marked("None", now == ""), value: "none"}}
	for _, personality := range agentprompt.Personalities(settings) {
		offers = append(offers, offer{label: marked(personality.Name, personality.Name == now), value: personality.Name})
	}
	if !a.choose(r, "Pick the agent's personality.", offers, func(ctx context.Context, value string) (string, error) {
		return a.Personality(ctx, r.sessionID(), value)
	}) {
		return a.Personality(ctx, id, "")
	}
	return "", nil
}
