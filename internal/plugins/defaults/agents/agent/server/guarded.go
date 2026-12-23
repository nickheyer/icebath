package server

import (
	"context"
	"errors"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// picking carries model-safeguard prompt context through a model selection call.
type picking struct {
	// Confirmation token supplied by the caller, or empty.
	confirmed string
	// True if initiated by an automated run rather than a user action.
	run bool
	// True when no interactive user is available to confirm prompts.
	unattended bool
	// Change scope: session (empty), global profile, or next turn only (reach.go).
	reach string
}

type pickingKey struct{}

// pickedBy attaches user confirmation and attendance flags to ctx for model safeguard checks.
func pickedBy(ctx context.Context, token string, unattended bool) context.Context {
	if token == "" && !unattended {
		return ctx
	}
	return context.WithValue(ctx, pickingKey{}, picking{confirmed: token, unattended: unattended})
}

// runPick marks ctx as an automated model selection by a running job.
func runPick(ctx context.Context, unattended bool) context.Context {
	return context.WithValue(ctx, pickingKey{}, picking{run: true, unattended: unattended})
}

// vetPick evaluates model safeguards for a proposed model/provider change, prompting or refusing if required.
func (a *Agent) vetPick(ctx context.Context, r *run, values map[string]any) (string, error) {
	model, _ := values[agentconfig.Model].(string)
	named, _ := values[agentconfig.Provider].(string)
	settings := a.ownSettings(r)
	_, current, _ := a.routeBy(r, settings, a.viewing(r))
	instance, route, err := a.routeModelBy(settings, named, settings.GetString(agentconfig.Provider), model, a.viewing(r))
	if err != nil && (instance.ID == "" || route.Model == "") {
		// The switch path rejects unknown providers or models with its own error.
		return "", nil
	}
	// Route without requiring ready credentials so safeguards can inspect provider kind, model, pricing, and tier.
	how, _ := ctx.Value(pickingKey{}).(picking)
	pick := models.Pick{Route: route, From: current.Model}
	if !how.run {
		pick.Held, _, _, _ = a.dial(r)
	}
	host := a.models.Host()
	g := host.Guards(ctx, settings, pick)
	if len(g.Warnings) == 0 {
		return "", nil
	}
	if never := g.Never(); len(never) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return "", errors.New(g.Refusal(never, false))
	}
	// Automatically allow confirmed global profile models so future picks do not re-prompt.
	confirmed := func() (string, error) {
		if how.reach != reach.Global {
			return "", nil
		}
		if err := host.Allow(a.config.In(r.profileName()), g); err != nil {
			return "", err
		}
		return "icebath will not ask about " + route.Model + " again because it is the profile's model.", nil
	}
	if g.Confirmed(how.confirmed) {
		host.Answered(g, models.AnsweredOnce)
		return confirmed()
	}
	if !how.unattended {
		subject := "Switch this session to " + g.Picked()
		switch how.reach {
		case reach.Global:
			subject = "Make " + g.Picked() + " the profile's model"
		case reach.Once:
			subject = "Answer your next message with " + g.Picked()
		}
		if answer, asked := a.affirmPick(ctx, r, g, subject); asked {
			switch answer {
			case approvals.Once:
				host.Answered(g, models.AnsweredOnce)
				return confirmed()
			case approvals.Always:
				host.Answered(g, models.AnsweredAlways)
				if err := host.Allow(a.config.In(r.profileName()), g); err != nil {
					return "", err
				}
				return "icebath will not ask about " + route.Model + " again: it is listed in Approved models under Model safeguards in /settings.", nil
			}
			host.Answered(g, models.AnsweredNo)
			return "", errors.New("Nothing changed: you chose to keep " + a.modelWords(r) + " instead of " + g.Picked() + ".")
		}
	}
	stopping := g.Stopping()
	if len(stopping) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return "", errors.New(g.Refusal(stopping, true))
	}
	host.Answered(g, models.AnsweredOnce)
	return "Model safeguards warn about this model (" + warnedOf(g.Warnings) + "), and settings allow unattended runs to use it.", nil
}

// warnedOf formats safeguard warning titles as a comma-separated lowercase list.
func warnedOf(warnings []models.Warning) string {
	said := make([]string, len(warnings))
	for i, w := range warnings {
		said[i] = strings.ToLower(w.Title)
	}
	return strings.Join(said, ", ")
}

// affirmPick prompts the user in the active surface to confirm a guarded model selection.
func (a *Agent) affirmPick(ctx context.Context, r *run, g models.Guarded, subject string) (string, bool) {
	c, ok := a.asked(ctx, r)
	if !ok {
		return "", false
	}
	lasting := ""
	if g.Lasting() {
		lasting = "Proceed and stop asking about this"
	}
	return a.approvals.Affirm(ctx, c, approvals.Affirmation{Title: g.Title(), Subject: subject, Detail: g.Text(), Key: g.Token,
		Lasting: lasting})
}

// asked constructs an approvals.Context for the session, returning false if the session cannot be loaded.
func (a *Agent) asked(ctx context.Context, r *run) (approvals.Context, bool) {
	store, err := a.store()
	if err != nil {
		return approvals.Context{}, false
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return approvals.Context{}, false
	}
	return approvals.Context{Session: r.sessionID(), Config: a.settings(r), Source: surfaceOf(session), Finite: r.finite.Load() || r.oneshot,
		Launched: r.launched.Load()}, true
}

// fallen holds the safeguard evaluation outcome for a fallback chain candidate.
type fallen struct {
	skip bool
	note string
}

// fallbackGuard checks model safeguards for a fallback chain candidate without holding the run lock.
func (a *Agent) fallbackGuard(r *run, settings *config.Config, next provider.Route, failed provider.Route) fallen {
	host := a.models.Host()
	g := host.Guards(a.ctx, settings, models.Pick{Route: next, From: failed.Model})
	if len(g.Warnings) == 0 {
		return fallen{}
	}
	shown := next.Model + " on " + a.providerTitle(settings, next.Provider)
	if len(g.Never()) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return fallen{skip: true, note: "Skipped fallback model " + shown + ": Model safeguards in /settings never allow it (" +
			warnedOf(g.Never()) + ")."}
	}
	if c, ok := a.asked(a.ctx, r); (!ok || !a.approvals.Answerable(c)) && len(g.Stopping()) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return fallen{skip: true, note: "Skipped fallback model " + shown + ": no user is present to confirm it (" + warnedOf(g.Stopping()) + ")."}
	}
	return fallen{note: " Model safeguards warn about it: " + warnedOf(g.Warnings) + "."}
}
