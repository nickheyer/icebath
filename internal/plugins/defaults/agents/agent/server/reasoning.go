package server

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// weakest returns the lowest supported non-"none" reasoning effort for the model's wire format.
func weakest(facts provider.Facts, fields provider.ReasoningFields) string {
	if efforts := facts.EffortsFor(fields.Effort); len(efforts) > 0 {
		if effort := provider.ClampEffort("none", efforts, nil); effort != "none" {
			return effort
		}
	}
	return floorEffort
}

// reasoningOf normalizes effort against model capabilities and learned provider refusals.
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

// reasoningMandatory reports whether err indicates the provider requires reasoning or rejected the requested effort.
func reasoningMandatory(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.Kind != provider.ErrInvalidRequest && failure.StatusCode != 400 && failure.StatusCode != 422 {
		return false
	}
	return failure.Reason == provider.ReasonReasoningMandatory || strings.Contains(strings.ToLower(err.Error()), "reasoning is mandatory") ||
		auxiliary.ReasoningRefused(err) || auxiliary.ReasoningRequired(err)
}

// listedLevels extracts supported reasoning effort levels from provider error messages.
var listedLevels = regexp.MustCompile(`(?i)\bsupported levels?\s*:\s*([\w ,]+)`)

// levelsOf returns supported reasoning levels parsed from err, intersected with known.
func levelsOf(err error, known []string) []string {
	found := listedLevels.FindStringSubmatch(strings.ToLower(err.Error()))
	if found == nil {
		return nil
	}
	var levels []string
	for _, word := range strings.FieldsFunc(found[1], func(c rune) bool { return c < 'a' || c > 'z' }) {
		if provider.Rung(word) >= 0 && !slices.Contains(levels, word) && (len(known) == 0 || slices.Contains(known, word)) {
			levels = append(levels, word)
		}
	}
	return levels
}

// refuseReasoning learns a provider reasoning-effort refusal and notifies the session to retry.
func (a *Agent) refuseReasoning(r *run, settings *config.Config, route provider.Route, err error) bool {
	if !reasoningMandatory(err) || route.Model == "" {
		return false
	}
	key := routeKey(route)
	if r.recovery.reasoned[key] {
		return false
	}
	addKey(&r.recovery.reasoned, key)
	facts := a.facts(a.ctx, settings, route)
	fields := provider.ReasoningFieldsOf(route.Mode)
	sent := a.reasoningOf(a.ctx, settings, route, a.effort(r))
	known := facts.EffortsFor(fields.Effort)
	levels := levelsOf(err, known)
	var note string
	switch {
	case sent != "" && sent != "none" && facts.Sends(fields.Effort):
		// Clamp requested effort to the model's known supported levels.
		wire := sent
		if len(known) > 0 {
			wire = provider.ClampEffort(sent, known, nil)
		}
		if clamped := provider.ClampEffort(wire, levels, nil); len(levels) > 0 && clamped != wire && provider.Rung(clamped) >= 0 {
			a.learn(settings, route, func(learned *provider.Facts) { learned.Refuse(fields.Effort, provider.OneOf(levels...)) })
			note = fmt.Sprintf("⚠ %s rejects reasoning effort %s, so it uses %s (it accepts %s). Trying again.", route.Model, wire, clamped,
				strings.Join(levels, ", "))
			log.Warn().Msgf("Reasoning-effort recovery: %s takes the efforts %s, so %s moves to %s", route.Model, strings.Join(levels, ", "),
				wire, clamped)
			break
		}
		a.learn(settings, route, func(learned *provider.Facts) { learned.Refuse(fields.Effort, provider.RemedyDrop) })
		note = fmt.Sprintf("⚠ %s does not accept reasoning effort %s, so requests to it use the provider's default. Trying again.", route.Model,
			wire)
		log.Warn().Msgf("Reasoning-effort recovery: dropping reasoning config for %s", route.Model)
	case sent == "none" && facts.TurnsOff(fields):
		required := auxiliary.ReasoningRequired(err)
		a.learn(settings, route, func(learned *provider.Facts) {
			learned.Refuse(fields.Switch, provider.RemedyOn)
			if len(levels) > 0 {
				learned.Refuse(fields.Effort, provider.OneOf(levels...))
			}
			if required {
				learned.Reasoning.Known, learned.Reasoning.Takes, learned.Reasoning.Mandatory = true, true, true
			}
		})
		weak := weakest(facts, fields)
		if effort := provider.ClampEffort("none", levels, nil); len(levels) > 0 && effort != "none" {
			weak = effort
		}
		note = fmt.Sprintf("⚠ %s can't turn reasoning off, so requests to it use %s reasoning effort. Trying again.", route.Model, weak)
		log.Warn().Msgf("Reasoning-disable recovery: stepping reasoning up to the weakest effort for %s", route.Model)
	default:
		return false
	}
	a.tell(r, note)
	return true
}
