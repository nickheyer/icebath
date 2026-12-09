package server

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentlaunch "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/launch"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Why the main model's provider could not be used in a way a new sign-in fixes, kept on the session's fallback state while the session
// runs on the route the fallback gave, so the words of a turn that route then fails lead with it
type signInFailure struct {
	// Provider of the profile, and the name a user knows it by
	provider, title string
	// The failure in words, masked and cut to 300 characters, and where it is signed in again
	why, relogin string
	// Code of the failure, and whether the provider refused the saved sign-in rather than it not being readable here
	code    string
	refused bool
	// What to switch to when the provider's sign-in can't be renewed any more, empty otherwise
	remedy string
}

// Longest the failure's words are kept, and the fallback's in the place of a reason no word covers
const (
	signInWhy      = 300
	fallbackDetail = 160
)

// Code of a sign-in failure the provider says passes in a moment, which no new sign-in fixes
const passingSignIn = "temporarily_unavailable"

// The failure as a new sign-in fixes it, nil for one it does not: a limit, an entitlement, a passing outage, a setting that names nothing,
// a provider turned off. A sign-in or renewal the provider refused, accounts that can't sign in or are not connected, and the provider
// refusing the account of a request all count, so every way a dead sign-in pushes a session to its fallback leads the same way
func signInOf(err error, instance provider.Instance) *signInFailure {
	if err == nil {
		return nil
	}
	if _, ok := errors.AsType[*credentials.NotConfigured](err); ok {
		return nil
	}
	failure := &signInFailure{provider: instance.ID, title: cmp.Or(instance.Label(), instance.ID)}
	var why string
	if auth, ok := errors.AsType[*credentials.AuthError](err); ok {
		// A sign-in that can't be renewed any more is told with what to switch to whatever wait its last renewal was asked
		switch {
		case credentials.Limited(err), auth.RetryAfter > 0 && auth.Code != credentials.Discontinued, credentials.Entitlement(auth.Code),
			auth.Code == passingSignIn, auth.Code == credentials.ModelRateLimited:
			return nil
		}
		failure.code = auth.Code
		failure.refused = credentials.Refused(auth.Code) || auth.Relogin
		why = auth.Error()
		if auth.Code == credentials.Discontinued {
			// The message is the remedy itself, so the failure is told by its cause alone, without what the remedy already says
			failure.remedy = strs.Full(auth.Message)
			why = ""
			if auth.Err != nil {
				why = untold(auth.Err.Error(), failure.remedy)
			}
		}
	} else if unready, ok := errors.AsType[*credentials.Unready](err); ok {
		if unready.Stop != credentials.StopSignIn && unready.Stop != credentials.StopUnset {
			return nil
		}
		failure.refused = unready.Stop == credentials.StopSignIn
		why = cmp.Or(unready.Short, unready.Text)
	} else if refusal, ok := errors.AsType[*provider.APIError](err); ok && refusal.Kind == provider.ErrAuth {
		failure.code, failure.refused = refusal.Code, true
		why = cmp.Or(strings.TrimSpace(refusal.Message), refusal.Error())
	} else {
		return nil
	}
	name := profileOf(instance)
	failure.relogin = credentials.Relogin(failure.title)
	if name != "" && name != profile.Default {
		failure.relogin = strings.TrimSuffix(failure.relogin, ".") + " on the profile " + name + "."
	}
	failure.why = strs.Fit(maskedFailure(name, strs.Line(why)), signInWhy, "...")
	return failure
}

// The text without each of its sentences the other already says, so a cause told beside its remedy does not say the remedy twice
func untold(text, said string) string {
	var kept []string
	for _, sentence := range strings.SplitAfter(strings.TrimSpace(text), ". ") {
		if sentence = strings.TrimSpace(sentence); sentence != "" && !strings.Contains(said, strings.TrimSuffix(sentence, ".")) {
			kept = append(kept, sentence)
		}
	}
	return strings.Join(kept, " ")
}

// Name of the profile whose settings the provider reads, empty when it reads none
func profileOf(instance provider.Instance) string {
	if cfg := instance.Settings.Config(); cfg != nil {
		return cfg.Profile()
	}
	return ""
}

// Whether a failure to have a route moves the session to its fallback chain: a sign-in or its renewal that failed, accounts none of which
// can take the request, a profile with no provider ready, a provider turned off. Any other failure is a setting that names something wrong,
// which no fallback hides
func reroutes(err error) bool {
	if _, ok := errors.AsType[*credentials.NotConfigured](err); ok {
		return true
	}
	if _, ok := errors.AsType[*credentials.AuthError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*credentials.Unready](err); ok {
		return true
	}
	_, ok := errors.AsType[*provider.Disabled](err)
	return ok
}

// Moves a session whose main route can't be had before any request goes out onto its fallback chain, as a failed request would, keeping
// the main provider's sign-in failure. false when the failure is no reason to fall back, a fallback is already active, a limit resets
// soon enough to wait for, or the chain is spent, and the turn then ends with the main route's own failure. The next turn has the main
// route again first, as each message resolves it anew
func (a *Agent) unroutable(ctx context.Context, r *run, settings *config.Config, err error) bool {
	if err == nil || !reroutes(err) {
		return false
	}
	r.mu.Lock()
	active := r.failover != nil && r.failover.active.Model != ""
	r.mu.Unlock()
	if active || len(a.chain(settings)) == 0 {
		return false
	}
	failed := a.unrouted(r, settings, err)
	name := settings.Profile()
	reason := strings.TrimSuffix(strs.Line(maskedFailure(name, credentials.Explain(err, name))), ".")
	if !a.failover(ctx, r, settings, failed, err, reason) {
		return false
	}
	limited := credentials.Limited(err)
	var to provider.Route
	r.mu.Lock()
	if f := r.failover; f != nil {
		f.resolving = true
		// A limit keeps the main route aside until it resets, any other failure is looked at again by the next turn
		if !limited {
			f.until = time.Now()
		}
		to = f.active
	}
	r.mu.Unlock()
	wording := "auth failed"
	if limited {
		wording = "rate-limited (429)"
	}
	log.Warn().Str("session", r.sessionID()).Msgf("Primary provider %s (%s). Falling back to %s/%s", wording, reason, to.Provider, to.Model)
	return true
}

// The main route as far as it is known when it can't be had: what a view of it gives, otherwise the provider and model the session's
// settings name, the provider turned off when the failure names it
func (a *Agent) unrouted(r *run, settings *config.Config, err error) provider.Route {
	if _, route, _ := a.routeBy(r, settings, a.viewing(r)); route.Provider != "" {
		return route
	}
	r.mu.Lock()
	name, model := r.provider, r.model
	r.mu.Unlock()
	t := a.resolver().Expand(settings, providertarget.Target{Provider: cmp.Or(name, strings.TrimSpace(settings.GetString(agentconfig.Provider))),
		Model: cmp.Or(model, strings.TrimSpace(settings.GetString(agentconfig.Model)))})
	if off, ok := errors.AsType[*provider.Disabled](err); ok {
		t.Provider = cmp.Or(t.Provider, off.ID)
	}
	return provider.Route{Provider: t.Provider, Model: t.Model}
}

// The words a failed turn ends with, without the mark of a failed turn, masked: led by the main provider's sign-in failure when the turn
// failed on the fallback the session moved to for it, with what a client needs to offer the sign-in. A turn that ran on another route, such
// as one a pick for one reply, a mixture, the voice mode model or another account of the session gave, reads only its own failure. Called
// with r.mu held
func (a *Agent) ledFailure(r *run, err error) (string, *agentv1.SignIn) {
	said := maskedFailure(r.profile, strings.TrimPrefix(err.Error(), agentlaunch.Failed))
	f := r.failover
	if f == nil || f.signIn == nil || f.active.Model == "" || r.sent == nil {
		return said, nil
	}
	failed := r.sent.route
	if routeKey(failed) != routeKey(f.active) || failed.Account != f.active.Account {
		return said, nil
	}
	s := f.signIn
	fallback := f.active.Model + " on " + f.instance.Label()
	words := s.lead(fallback, fallbackProblem(failed, f.plan, err, said))
	if said != "" {
		words += "\n\nThe fallback said: " + said
	}
	return words, &agentv1.SignIn{SessionId: r.sessionID(), Provider: s.provider, ProviderTitle: s.title, Relogin: s.relogin, Why: s.why,
		Fallback: fallback}
}

// The lead of a failed turn's words: the main provider wants a new sign-in, and the fallback the session moved to failed as problem says
func (s *signInFailure) lead(fallback, problem string) string {
	why := ""
	if text := strings.TrimSuffix(strings.TrimSpace(s.why), "."); text != "" {
		why = " (" + text + ")"
	}
	moved := ", so icebath moved to the fallback model " + fallback + ", and the fallback " + problem + "."
	if s.remedy != "" {
		what := "icebath could not use your saved " + s.title + " sign-in"
		if s.refused {
			what = s.title + " refused its saved sign-in"
		}
		return "⚠ " + what + why + moved + " " + s.remedy + " Adding credit to the fallback only keeps it running."
	}
	return "⚠ " + s.title + " needs you to sign in again. " + s.relogin + " Its sign-in failed" + why + moved + " Signing in to " + s.title +
		" again fixes this. Adding credit to the fallback only keeps it running."
}

// What came of the fallback's request, to follow "the fallback": the refusal's kind in words, otherwise the first line of what it said.
// plan is whether the route's provider shows the usage of a subscription plan
func fallbackProblem(route provider.Route, plan bool, err error, said string) string {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
	case failure.StatusCode == 402 || failure.Kind == provider.ErrQuota || billingWords.MatchString(failure.Message):
		// A subscription signed in with OAuth gets the same words for its content filter, so its refusal only says so
		if route.Auth == provider.AuthOAuth && failure.StatusCode != 402 && plan {
			return "said it is out of credit or over its usage limit"
		}
		return "is out of credit or over its usage limit"
	case failure.Kind == provider.ErrAuth:
		return "refused its sign-in as well"
	case failure.Kind == provider.ErrRateLimit:
		return "is limiting requests"
	case overloaded(failure):
		return "is overloaded"
	case failure.Kind == provider.ErrServer:
		return "had a server error"
	case failure.Kind == provider.ErrNetwork:
		return "did not answer in time"
	case failure.Kind == provider.ErrModelNotFound:
		return "does not have the model"
	}
	first, _, _ := strings.Cut(strings.TrimSpace(said), "\n")
	if first = strings.TrimSuffix(strings.TrimSpace(first), "."); first == "" {
		return "failed too"
	}
	return "failed too (" + strs.Fit(first, fallbackDetail, "...") + ")"
}

// The refusal of a message from the terminal app that no route can take, with a detail a client routes on: no provider set up, a provider
// out of credit, one whose every account waits out a limit, which says when the first frees up, or one that needs a new sign-in. nil when
// the message can go: a route can be had, the session has a fallback chain that moves the turn, a reply runs that the message steers or
// waits behind, or the turn runs elsewhere than the main route, on a subagent's, a mixture's or a pick for the next reply
func (a *Agent) unready(ctx context.Context, r *run, settings *config.Config) error {
	r.mu.Lock()
	busy := r.busy
	r.mu.Unlock()
	if busy || r.subagent() != nil || strings.TrimSpace(settings.GetString(agentconfig.MixtureActive)) != "" || len(a.chain(settings)) > 0 {
		return nil
	}
	if kept, ok := a.onceOf(r); ok && !kept.Taken {
		return nil
	}
	_, _, err := a.step(ctx, r)
	if err == nil {
		return nil
	}
	var (
		code   connect.Code
		detail string
		text   string
	)
	if missing, ok := errors.AsType[*credentials.NotConfigured](err); ok {
		code, detail, text = connect.CodeFailedPrecondition, agentconfig.ProviderNotConfigured, missing.Text
	} else if stopped, ok := errors.AsType[*credentials.Unready](err); ok {
		text = stopped.Text
		switch stopped.Stop {
		case credentials.StopBilling:
			code, detail = connect.CodeResourceExhausted, agentconfig.ProviderCredentialsExhausted
		case credentials.StopWaiting:
			code, detail = connect.CodeResourceExhausted, agentconfig.ProviderRateLimited
		case credentials.StopSignIn:
			code, detail = connect.CodeUnauthenticated, agentconfig.ProviderSignIn
		default:
			code, detail = connect.CodeFailedPrecondition, agentconfig.ProviderNotConfigured
		}
	} else {
		return nil
	}
	// The terminal app, the one client this refusal goes to, says the message was not sent before the reason
	return connect.NewError(code, strs.Full(maskedFailure(r.profileName(), text))).WithDetail(&connect.ErrorDetail{Type: detail})
}
