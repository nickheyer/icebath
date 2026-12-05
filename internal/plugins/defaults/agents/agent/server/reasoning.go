package server

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// weakest returns the weakest effort the model takes on a wire that puts reasoning in the fields given, other than none: the weakest a
// source or a refusal names, otherwise the weakest effort every reasoning wire takes.
func weakest(facts provider.Facts, fields provider.ReasoningFields) string {
	if efforts := facts.EffortsFor(fields.Effort); len(efforts) > 0 {
		if effort := provider.ClampEffort("none", efforts, nil); effort != "none" {
			return effort
		}
	}
	return floorEffort
}

// reasoningOf returns the effort a request on the route sends for the effort the session asks: the provider's own default once the
// provider refused the effort field for the model, and the model's weakest effort for reasoning switched off where the model can't switch
// it off. The provider's refusals are kept with the model's facts, so every session on the route starts from them.
func (a *Agent) reasoningOf(ctx context.Context, settings *config.Config, route provider.Route, effort string) string {
	if effort == "" || route.Model == "" {
		return effort
	}
	facts := a.facts(ctx, settings, route)
	fields := provider.ReasoningFieldsOf(route.Mode)
	switch {
	case effort == "none" && !facts.TurnsOff(fields):
		return weakest(facts, fields)
	case effort != "none" && !facts.Sends(fields.Effort):
		return ""
	}
	return effort
}

// Whether the failure is the route refusing the reasoning the request asked for
func reasoningMandatory(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.Kind != provider.ErrInvalidRequest && failure.StatusCode != 400 && failure.StatusCode != 422 {
		return false
	}
	return failure.Reason == "reasoning_mandatory" || strings.Contains(strings.ToLower(err.Error()), "reasoning is mandatory") ||
		auxiliary.ReasoningRefused(err) || auxiliary.ReasoningRequired(err)
}

// refuseReasoning learns a provider's reasoning field refusal for the route's model and notifies the session's windows. The request
// is sent again without the field, and every later request on the route starts from the refusal. A refused effort leaves the provider's
// default. A refused off switch leaves the model's weakest effort. It is false when the failure is not such a refusal or the model's facts
// already have it.
func (a *Agent) refuseReasoning(r *run, settings *config.Config, route provider.Route, err error) bool {
	if !reasoningMandatory(err) || route.Model == "" {
		return false
	}
	facts := a.facts(a.ctx, settings, route)
	fields := provider.ReasoningFieldsOf(route.Mode)
	sent := a.reasoningOf(a.ctx, settings, route, a.effort(r))
	var note string
	switch {
	case sent != "" && sent != "none" && facts.Sends(fields.Effort):
		a.learn(settings, route, func(learned *provider.Facts) { learned.Refuse(fields.Effort, provider.RemedyDrop) })
		note = fmt.Sprintf("⚠ %s does not accept reasoning effort %s, so requests to it use the provider's default. Trying again.", route.Model,
			sent)
		log.Warn().Msgf("Reasoning-effort recovery: dropping reasoning config for %s", route.Model)
	case sent == "none" && facts.TurnsOff(fields):
		required := auxiliary.ReasoningRequired(err)
		a.learn(settings, route, func(learned *provider.Facts) {
			learned.Refuse(fields.Switch, provider.RemedyOn)
			if required {
				learned.Reasoning.Known, learned.Reasoning.Takes, learned.Reasoning.Mandatory = true, true, true
			}
		})
		note = fmt.Sprintf("⚠ %s can't turn reasoning off, so requests to it use %s reasoning effort. Trying again.", route.Model,
			weakest(facts, fields))
		log.Warn().Msgf("Reasoning-disable recovery: stepping reasoning up to the weakest effort for %s", route.Model)
	default:
		return false
	}
	a.tell(r, note)
	return true
}
