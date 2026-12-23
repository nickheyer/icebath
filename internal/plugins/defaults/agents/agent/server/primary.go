package server

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// signInFailure records primary-provider auth failure details for display when a fallback also fails.
type signInFailure struct {
	// Provider ID and display name.
	provider, title string
	// Masked failure detail (up to 300 chars) and relogin hint.
	why, relogin string
	// Failure code and whether the provider rejected saved credentials.
	code    string
	refused bool
	// Recommended migration when credentials are discontinued.
	remedy string
}

// Max character limits for primary auth details and fallback summaries.
const (
	signInWhy      = 300
	fallbackDetail = 160
)

// passingSignIn marks transient provider auth outages that do not require re-authentication.
const passingSignIn = "temporarily_unavailable"

// signInOf extracts actionable sign-in failure details from err, or nil if re-authentication would not help.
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
		// Skip transient rate-limit and entitlement errors, keeping discontinued notices regardless.
		switch {
		case credentials.Limited(err), auth.RetryAfter > 0 && auth.Code != credentials.Discontinued, credentials.Entitlement(auth.Code),
			auth.Code == passingSignIn, auth.Code == credentials.ModelRateLimited:
			return nil
		}
		failure.code = auth.Code
		failure.refused = credentials.Refused(auth.Code) || auth.Relogin
		why = auth.Error()
		if auth.Code == credentials.Discontinued {
			// Omit sentences already covered by the remedy text.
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

// untold returns sentences from text not already present in said.
func untold(text, said string) string {
	var kept []string
	for _, sentence := range strings.SplitAfter(strings.TrimSpace(text), ". ") {
		if sentence = strings.TrimSpace(sentence); sentence != "" && !strings.Contains(said, strings.TrimSuffix(sentence, ".")) {
			kept = append(kept, sentence)
		}
	}
	return strings.Join(kept, " ")
}

// profileOf returns the profile name from instance's config, or empty.
func profileOf(instance provider.Instance) string {
	if cfg := instance.Settings.Config(); cfg != nil {
		return cfg.Profile()
	}
	return ""
}

// reroutes reports whether a route-resolution error should trigger fallback to the configured chain.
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

// unroutable fails over to the fallback chain when the primary route fails before sending a request, returning true if failover occurred.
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
		// Keep rate-limited primary routes parked until reset, and re-check other errors next turn.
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

// unrouted reconstructs the primary provider and model route from error context or session settings.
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

// ledFailure prefixes a fallback failure message with the primary provider's auth error and returns a SignIn prompt when applicable (r.mu held).
func (a *Agent) ledFailure(r *run, err error) (string, *agentv1.SignIn) {
	said := maskedFailure(r.profile, err.Error())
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
		words += "\n\nThe fallback reported: " + said
	}
	signIn := &agentv1.SignIn{SessionId: r.sessionID(), Provider: s.provider, ProviderTitle: s.title, Relogin: s.relogin, Why: s.why,
		Fallback: fallback}
	signIn.Words, signIn.Remedies = agentfailure.SignInWords(signIn), agentfailure.SignInRemedies(signIn)
	return words, signIn
}

// lead formats the primary auth failure and fallback failure into a user-facing notice.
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
		return what + why + moved + " " + s.remedy + " Adding credit to the fallback only keeps it running."
	}
	return s.title + " needs you to sign in again. " + s.relogin + " Its sign-in failed" + why + moved + " Signing in to " + s.title +
		" again fixes this. Adding credit to the fallback only keeps it running."
}

// fallbackProblem summarizes the fallback route's failure for display after "the fallback".
func fallbackProblem(route provider.Route, plan bool, err error, said string) string {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
	case failure.StatusCode == 402 || failure.Kind == provider.ErrQuota || billingWords().MatchString(failure.Message):
		// OAuth subscription plans can return quota errors for content filters, so attribute the claim to the route.
		if route.Auth == provider.AuthOAuth && failure.StatusCode != 402 && plan {
			return "reported being out of credit or over its usage limit"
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

// unready checks whether a new turn can start on the main route and returns a structured Connect error if not.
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
	// Return masked error detail for client routing.
	return connect.NewError(code, strs.Full(maskedFailure(r.profileName(), text))).WithDetail(&connect.ErrorDetail{Type: detail})
}
