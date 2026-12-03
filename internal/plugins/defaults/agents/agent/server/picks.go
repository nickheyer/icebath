package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

const (
	// Id of the one question a command asks
	pickQuestion = "pick"
	// What a person picks, or writes, to have the session take the setting of new sessions again, as the commands take it
	resetPick = "reset"
	// Most models of one provider a session offers to pick from; any other is written as the answer
	pickedModels = 50
)

// One thing a person may pick from the question a command asks: what the session shows, and what the command takes for it
type offer struct {
	label, value string
}

// The label of an offer, marked when it is what the session has now
func marked(label string, now bool) string {
	if now {
		return label + " · In use"
	}
	return label
}

// Asks the person the question with the offers as its choices, in place of the list a command typed bare in a chat app gives elsewhere,
// and has then do the command with the value of the offer picked, or with what the person wrote in place of a choice where the window
// that shows the question takes that. Only its choices answer it in a chat app, so whatever else the person writes there goes on as a
// message and the question waits no more. False where questions wait already, which the person answers first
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

// Ends the question a command asked, r.mu held: the session shows it no more, and the command goes on in the background with the first
// of the values answered, telling the session what came of it as the command typed whole would. With no value it only ends
func (a *Agent) pickedAnswer(r *run, values []string) {
	picked := r.picked
	r.questions, r.settled, r.picked = nil, nil, nil
	r.publish(questionsEvent(&agentv1.Questions{}))
	if len(values) == 0 {
		return
	}
	a.aside(func() {
		note, err := picked(a.ctx, values[0])
		if err != nil {
			note = refused(err)
		}
		if note == "" {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		a.notify(r, note)
	})
}

// /model alone in a chat app: asks which of the providers of the profile that are ready answers, then which of its models, and holds the
// session to the model picked; a provider alone goes straight to its models. What /model alone says elsewhere where nothing can be
// picked or a question waits already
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
	// The model in use, marked among those of its own provider alone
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

// Asks which model of the provider answers in the session, then how far the pick reaches, the model in use marked; false with
// what to do instead where the provider lists no models to pick from or a question waits already
func (a *Agent) pickModel(ctx context.Context, r *run, instance provider.Instance, now string) (string, bool) {
	settings := a.settings(r)
	// The models picked for the provider, each labelled as its settings write it, else those it offers as its list was last read
	ids, labels := instance.Models, instance.Listed
	if len(ids) == 0 {
		if route, err := a.viewing(r)(instance, ""); err == nil {
			ids = a.models.Host().Catalog(ctx, settings, route, false).IDs
			labels = ids
		}
	}
	if len(ids) == 0 {
		return fmt.Sprintf("%s lists no models to pick from. Type /model with the name of one and --provider %s.", instance.Label(),
			instance.ID), false
	}
	offers := make([]offer, 0, min(len(ids), pickedModels))
	for i, model := range ids[:min(len(ids), pickedModels)] {
		label := model
		if i < len(labels) {
			label = labels[i]
		}
		offers = append(offers, offer{label: marked(label, model == now), value: model})
	}
	text := "Pick the model of " + instance.Label() + " that answers in this session."
	if len(ids) > pickedModels {
		text += fmt.Sprintf(" %d more are not listed: type /model with the name of one and --provider %s to have it.", len(ids)-pickedModels,
			instance.ID)
	}
	asked := a.choose(r, text, offers, func(ctx context.Context, value string) (string, error) {
		// How far the pick reaches is asked before it takes effect
		return a.pickReach(ctx, r, instance.ID, value)
	})
	if !asked {
		return "Answer the question that waits in this session first, then type /model again.", false
	}
	return "", true
}

// /reasoning alone in a chat app: asks how hard the session's model thinks, the effort of new chats among the choices, and sets the one
// picked. What /reasoning alone says elsewhere where a question waits already
func (a *Agent) PickEffort(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	now := a.ownEffort(r)
	var offers []offer
	for _, level := range provider.EffortOptions(config.Option{})[1:] {
		offers = append(offers, offer{label: marked(level.Title, level.Value == now), value: level.Value})
	}
	offers = append(offers, offer{label: marked("The effort of new sessions", now == ""), value: resetPick},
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

// What a person picks to set the effort of the model in use in every session of the profile, which no effort's word can be
const modelPick = ":model"

// Asks how hard the model the session runs on thinks in every session of the profile, each level of the ladder and the profile's Reasoning
// effort among the choices, and sets the one picked; what to say instead where a question waits already
func (a *Agent) pickModelEffort(r *run) string {
	model, now := a.effortModel(r, false), a.modelEffort(r)
	if model == "" {
		return "This session has no model yet, so there is no model to set the effort of. Pick one with /model."
	}
	var offers []offer
	for _, level := range provider.LadderOptions() {
		offers = append(offers, offer{label: marked(level.Title, level.Value == now), value: level.Value})
	}
	offers = append(offers, offer{label: marked("Follow Reasoning effort", now == ""), value: resetPick})
	if !a.choose(r, "Pick how hard "+model+" thinks in every session of the profile.", offers, func(ctx context.Context, value string) (string, error) {
		return a.SetModelEffort(ctx, r.sessionID(), value, value == resetPick)
	}) {
		return "Answer the question that waits in this session first, then type /reasoning --model with a level."
	}
	return ""
}

// /fast alone in a chat app: asks how fast the session's model answers, among the speeds its model has and the speed of new chats, and
// sets the one picked. What /fast alone says elsewhere where the model has no faster speed or a question waits already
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
	offers = append(offers, offer{label: "The speed of new sessions", value: resetPick})
	if !a.choose(r, "This session runs at "+now+" speed. Pick how fast the model answers.", offers,
		func(ctx context.Context, value string) (string, error) {
			return a.SetSpeed(ctx, r.sessionID(), value, value == resetPick)
		}) {
		return a.SpeedNow(id)
	}
	return "", nil
}

// /personality alone in a chat app: asks which personality every session of the profile speaks with, none among them, and sets the one
// picked. What /personality alone says elsewhere where a question waits already
func (a *Agent) PickPersonality(ctx context.Context, id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings := a.settings(r)
	now := strings.ToLower(strings.TrimSpace(settings.GetString(agentconfig.Personality)))
	offers := []offer{{label: marked("No personality", now == ""), value: "none"}}
	for _, personality := range agentprompt.Personalities(settings) {
		offers = append(offers, offer{label: marked(personality.Name, personality.Name == now), value: personality.Name})
	}
	if !a.choose(r, "Pick the personality the agent speaks with.", offers, func(_ context.Context, value string) (string, error) {
		return a.Personality(r.sessionID(), value)
	}) {
		return a.Personality(id, "")
	}
	return "", nil
}
