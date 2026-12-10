package server

import (
	"context"
	"errors"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/reach"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How a pick of a model is answered where the guards of the models host warn of it, as the context of the pick says
type picking struct {
	// Token of the confirmation the user gave where they picked, such as in the picker of the app. Empty for none
	confirmed string
	// The pick is a run's, which no person made there and then: the switch of a session it holds is no user's switch
	run bool
	// Nobody can be asked: a run nobody watches
	unattended bool
	// How far the pick reaches: the session's (empty), the profile's or the next reply's alone (reach.go). A pick for the profile is a setting
	// picked, so one confirmed counts as accepted for good
	reach string
}

// Key of the context of a pick
type pickingKey struct{}

// The context of a pick a person made through a window or a program: the token of the confirmation they gave where they made it, empty
// for none. Unattended where nobody is there to answer, such as a query of the command line
func pickedBy(ctx context.Context, token string, unattended bool) context.Context {
	if token == "" && !unattended {
		return ctx
	}
	return context.WithValue(ctx, pickingKey{}, picking{confirmed: token, unattended: unattended})
}

// The context of the model a run names, which nobody can be asked about when the run is unattended
func runPick(ctx context.Context, unattended bool) context.Context {
	return context.WithValue(ctx, pickingKey{}, picking{run: true, unattended: unattended})
}

// What the guards of the models host say of the session landing on the values, answered as the context of the pick says: with nothing
// said it goes ahead. With the token of the user's confirmation it goes ahead. Otherwise the user is asked where they picked, the pick
// waiting for the answer; else, nobody to ask, it goes ahead only on what the settings let a run nobody watches use. The note to add to
// what the pick says, or the refusal that keeps the model the session had
func (a *Agent) vetPick(ctx context.Context, r *run, values map[string]any) (string, error) {
	model, _ := values[agentconfig.Model].(string)
	named, _ := values[agentconfig.Provider].(string)
	settings := a.ownSettings(r)
	_, current, _ := a.routeBy(r, settings, a.viewing(r))
	instance, route, err := a.routeModelBy(settings, named, settings.GetString(agentconfig.Provider), model, a.viewing(r))
	if err != nil && (instance.ID == "" || route.Model == "") {
		// A pick that names no provider or model of the profile is refused by the switch itself, in its own words
		return "", nil
	}
	// A provider not ready now still has its route read without a credential, so the guards judge its kind, model, prices and tier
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
	// A pick for the profile is a setting picked: confirmed, it counts as accepted for good
	confirmed := func() (string, error) {
		if how.reach != reach.Global {
			return "", nil
		}
		if err := host.Allow(a.config.In(r.profileName()), g); err != nil {
			return "", err
		}
		return "icebath won't ask about " + route.Model + " again because it is the profile's model.", nil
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
				return "icebath won't ask about " + route.Model + " again: it is listed in Approved models, under Model safeguards in /settings.", nil
			}
			host.Answered(g, models.AnsweredNo)
			return "", errors.New("Nothing changed: you chose to keep " + a.modelWords(r) + " rather than " + g.Picked() + ".")
		}
	}
	stopping := g.Stopping()
	if len(stopping) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return "", errors.New(g.Refusal(stopping, true))
	}
	host.Answered(g, models.AnsweredOnce)
	return "Model safeguards warn of it (" + warnedOf(g.Warnings) + "), and the settings let a run nobody watches use it.", nil
}

// Headings of the warnings, as a list said in words
func warnedOf(warnings []models.Warning) string {
	said := make([]string, len(warnings))
	for i, w := range warnings {
		said[i] = strings.ToLower(w.Title)
	}
	return strings.Join(said, ", ")
}

// Where the user of the session is asked about the pick, the window or the chat app the session is shown in, what the pick does said as the
// subject: their answer, and whether anyone could be asked
func (a *Agent) affirmPick(ctx context.Context, r *run, g models.Guarded, subject string) (string, bool) {
	c, ok := a.asked(ctx, r)
	if !ok {
		return "", false
	}
	lasting := ""
	if g.Lasting() {
		lasting = "Go ahead, stop asking about it"
	}
	return a.approvals.Affirm(ctx, c, approvals.Affirmation{Title: g.Title(), Subject: subject, Detail: g.Text(), Key: g.Token,
		Lasting: lasting})
}

// Who the session's prompts are put to, as its turns put them. false when its record can't be read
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

// What the guards say of an entry of the fallback chain the session would move to: whether it is skipped, and what is said of it
type fallen struct {
	skip bool
	note string
}

// fallbackGuard checks the guards for the session's next fallback chain entry. It runs while the session is not locked,
// because the guards can ask a provider for its prices. An entry the settings never allow is skipped. In a session where nobody can
// answer a question, an entry that the guards stop for an unwatched run is skipped too. Any other entry is used, with the guard warnings
// beside it. Alpha does not guard any chain, because the user set the chain up through the picker, which asks.
func (a *Agent) fallbackGuard(r *run, settings *config.Config, next provider.Route, failed provider.Route) fallen {
	host := a.models.Host()
	g := host.Guards(a.ctx, settings, models.Pick{Route: next, From: failed.Model})
	if len(g.Warnings) == 0 {
		return fallen{}
	}
	shown := next.Model + " on " + a.providerTitle(settings, next.Provider)
	if len(g.Never()) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return fallen{skip: true, note: "⚠ Skipped the fallback model " + shown + ": Model safeguards in /settings never allow it (" +
			warnedOf(g.Never()) + ")."}
	}
	if c, ok := a.asked(a.ctx, r); (!ok || !a.approvals.Answerable(c)) && len(g.Stopping()) > 0 {
		host.Answered(g, models.AnsweredRefused)
		return fallen{skip: true, note: "⚠ Skipped the fallback model " + shown + ": nobody is here to confirm it (" + warnedOf(g.Stopping()) + ")."}
	}
	return fallen{note: " Model safeguards warn of it: " + warnedOf(g.Warnings) + "."}
}
