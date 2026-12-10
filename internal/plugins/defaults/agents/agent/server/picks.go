package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

const (
	// Question id for the single question a command asks
	pickQuestion = "pick"
	// The value a user picks or writes to reset the session to the setting new sessions get, in the form the commands take
	resetPick = "reset"
)

// One thing a user may pick from the question a command asks: what the session shows, and what the command takes for it
type offer struct {
	label, value string
}

// An offer's label, marked when the offer is what the session has now
func marked(label string, now bool) string {
	if now {
		return label + " · In use"
	}
	return label
}

// Asks the user the question with the offers as its choices, in place of the list a bare command typed in a chat app gives elsewhere.
// Then runs the command with the value of the picked offer, or with the text the user wrote in place of a choice when the window showing
// the question accepts text. In a chat app only the choices answer it, so anything else the user writes there continues as a message
// and the question stops waiting. False when questions wait already, which the user answers first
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

// Ends the question a command asked, r.mu held. The session stops showing it, and the command continues in the background with the
// first answered value. It tells the session the outcome just like the full command typed by the user. The background work runs on the
// agent's context and speaks the answering request's language, or the session language when that request does not carry one. With no
// value it only ends
func (a *Agent) pickedAnswer(ctx context.Context, r *run, values []string) {
	picked := r.picked
	r.questions, r.settled, r.picked = nil, nil, nil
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

// /model typed bare in a chat app: asks which ready provider in the profile answers, then which of its models, and sets the session to
// the picked model. A single ready provider goes straight to its models. When nothing can be picked or a question waits already, it
// answers the way /model with no argument answers elsewhere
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
	// The model in use, marked only in its provider's model list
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
	text := "Pick the provider that answers in this session, then one of its models."
	if route.Model != "" {
		text = fmt.Sprintf("This session uses `%s` · %s. Pick the provider that answers here, then one of its models.",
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

// Asks which provider model answers in the session, then how far the pick reaches, and marks the model in use. Returns false with a
// note on what to do instead when the provider has no model list to pick from or a question waits already
func (a *Agent) pickModel(ctx context.Context, r *run, instance provider.Instance, now string) (string, bool) {
	settings := a.settings(r)
	// The models picked for the provider, each labelled in the form its settings write it. When none are picked, the models the provider
	// offered in its last read list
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
		// How far the pick reaches is asked before it takes effect
		return a.pickReach(ctx, r, instance.ID, value)
	})
	if !asked {
		return "Answer the question that waits in this session first, then type /model again.", false
	}
	return "", true
}

// /reasoning typed bare in a chat app: asks how hard the session's model thinks, with the effort for new chats among the choices, and
// sets the picked effort. When a question waits already, it answers the way /reasoning with no argument answers elsewhere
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

// The value a user picks to set the effort for the model in use in every profile session. It never collides with an effort name
const modelPick = ":model"

// Asks how hard the session's model thinks in every profile session, with each ladder level and the profile Reasoning effort among the
// choices, and sets the picked level. Returns what to say instead when a question waits already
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
		return "Answer the question that waits in this session first, then type /reasoning --model with a level."
	}
	return ""
}

// /fast typed bare in a chat app: asks how fast the session's model answers, among the speeds its model has and the speed for new chats,
// and sets the picked speed. When the model has no faster speed or a question waits already, it answers the way /fast with no argument
// answers elsewhere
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

// /personality typed bare in a chat app: asks which personality every profile session speaks with, with None among the choices, and
// sets the picked personality. When a question waits already, it answers the way /personality with no argument answers elsewhere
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
	if !a.choose(r, "Pick the personality the agent speaks with.", offers, func(ctx context.Context, value string) (string, error) {
		return a.Personality(ctx, r.sessionID(), value)
	}) {
		return a.Personality(ctx, id, "")
	}
	return "", nil
}
