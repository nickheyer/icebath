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
	// Token of the confirmation the person gave where they picked, such as in the picker of the app; empty for none
	confirmed string
	// The pick is a run's, which no person made there and then: the switch of a session it holds is no person's switch
	run bool
	// Nobody can be asked: a run nobody watches
	unattended bool
	// How far the pick reaches: the chat's (empty), the profile's or the next reply's alone (reach.go). A pick for the profile is a setting
	// picked, so one confirmed counts as accepted for good
	reach string
}

// Key of the context of a pick
type pickingKey struct{}

// The context of a pick a person made through a window or a program: the token of the confirmation they gave where they made it, empty
// for none; unattended where nobody is there to answer, such as a query of the command line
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
// said it goes ahead; with the token of the person's confirmation it goes ahead; else the person is asked where they picked, the pick
// waiting for the answer; else, nobody to ask, it goes ahead only on what the settings let a run nobody watches use. The note to add to
// what the pick says, or the refusal that keeps the model the session had
func (a *Agent) vetPick(ctx context.Context, r *run, values map[string]any) (string, error) {
	model, _ := values[agentconfig.Model].(string)
	named, _ := values[agentconfig.Provider].(string)
	settings := a.ownSettings(r)
	_, current, _ := a.routeIn(r, settings)
	_, route, err := a.routeModel(settings, named, settings.GetString(agentconfig.Provider), model)
	if err != nil {
		// A pick that can't be routed is refused by the switch itself, in its own words
		return "", nil
	}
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
		return "icebath won't ask about " + route.Model + " again, as the profile picked it.", nil
	}
	if g.Confirmed(how.confirmed) {
		host.Answered(g, models.AnsweredOnce)
		return confirmed()
	}
	if !how.unattended {
		subject := "Switch this chat to " + g.Picked()
		switch how.reach {
		case reach.Global:
			subject = "Make " + g.Picked() + " the model of the profile"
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
				return "icebath won't ask about " + route.Model + " again: Models not asked about, in Model guards of /settings, lists it.", nil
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
	return "Model guards warn of it (" + warnedOf(g.Warnings) + "), and the settings let a run nobody watches use it.", nil
}

// Headings of the warnings, as a list said in words
func warnedOf(warnings []models.Warning) string {
	said := make([]string, len(warnings))
	for i, w := range warnings {
		said[i] = strings.ToLower(w.Title)
	}
	return strings.Join(said, ", ")
}

// Where the person of the session is asked about the pick, the window or the chat the session is shown in, what the pick does said as the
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

// Who the session's prompts are put to, as its turns put them; false when its record can't be read
func (a *Agent) asked(ctx context.Context, r *run) (approvals.Context, bool) {
	store, err := a.store()
	if err != nil {
		return approvals.Context{}, false
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return approvals.Context{}, false
	}
	return approvals.Context{Session: r.sessionID(), Config: a.settings(r), Source: session.GetSource(), Finite: r.finite.Load() || r.oneshot},
		true
}

// What the guards say of an entry of the fallback chain the session would move to: whether it is skipped, and what is said of it
type fallen struct {
	skip bool
	note string
}

// What the guards say of every entry of the chain, by its route: one the settings never allow is skipped, and in a session nobody can be
// asked in, one a run nobody watches may not use; any other is used, with what the guards warn of said beside it. Alpha guards no chain:
// a person set it up through the picker, which asks
func (a *Agent) chainGuards(r *run, settings *config.Config, chain []provider.Route, failed provider.Route) map[string]fallen {
	out := map[string]fallen{}
	if len(chain) == 0 {
		return out
	}
	c, ok := a.asked(a.ctx, r)
	answerable := ok && a.approvals.Answerable(c)
	host := a.models.Host()
	for _, next := range chain {
		g := host.Guards(a.ctx, settings, models.Pick{Route: next, From: failed.Model})
		switch {
		case len(g.Warnings) == 0:
		case len(g.Never()) > 0:
			host.Answered(g, models.AnsweredRefused)
			out[routeKey(next)] = fallen{skip: true, note: "⚠ Skipped the fallback model " + next.Model + " on " + next.Provider + ": Model " +
				"guards in /settings never allow it (" + warnedOf(g.Never()) + ")."}
		case !answerable && len(g.Stopping()) > 0:
			host.Answered(g, models.AnsweredRefused)
			out[routeKey(next)] = fallen{skip: true, note: "⚠ Skipped the fallback model " + next.Model + " on " + next.Provider + ": nobody is " +
				"here to confirm it (" + warnedOf(g.Stopping()) + ")."}
		default:
			out[routeKey(next)] = fallen{note: " Model guards warn of it: " + warnedOf(g.Warnings) + "."}
		}
	}
	return out
}
