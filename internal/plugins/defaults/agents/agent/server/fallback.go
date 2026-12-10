package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	launchconfig "github.com/nickheyer/icebath/v2/internal/launch/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providertarget "github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// How long the primary waits after a failure that is no rate limit walked the whole chain
	exhaustedCooldown = 5 * time.Second
	// Longest a rate limited primary is left before it is tried again
	maxCooldown = 4 * time.Hour
)

// Words of a refusal for want of credit
var billingWords = regexp.MustCompile(`(?i)credits|insufficient funds|insufficient_quota|billing|quota exceeded|payment required|can only afford`)

// How the account of a route is read: for a request about to go out, or for a view that changes nothing
type routing = providertarget.Read

// The one resolver of where the agent's work runs: the main model, a mixture, a model shortcut, a helper model and a subagent alike
func (a *Agent) resolver() providertarget.Resolver {
	return providertarget.Resolver{Providers: a.providers, Credentials: a.credentials, Models: a.models.Host()}
}

// Routing of a request of the session under the context given: its account renewed when due, the session kept on the account it is on
func (a *Agent) requesting(ctx context.Context, r *run) routing {
	return routing(a.resolver().Seated(ctx, r.seat))
}

// Routing of a view of the session: everything read as it is kept, on the account the session is on
func (a *Agent) viewing(r *run) routing {
	return routing(a.resolver().Viewed(r.seat))
}

// Route of the session's next request as its settings give it, for a request about to go out
func (a *Agent) route(r *run) (provider.Instance, provider.Route, error) {
	return a.routeIn(r, a.settings(r))
}

// Route of the session on the settings given, for a request about to go out
func (a *Agent) routeIn(r *run, settings *config.Config) (provider.Instance, provider.Route, error) {
	return a.routeBy(r, settings, a.requesting(a.ctx, r))
}

// Route of the session on the settings given, its account read as the routing reads it: a run a backend of subagents runs its own way,
// otherwise the provider and model the settings name, through the one resolver. A session whose settings name no provider yet takes the
// one its client's ICEBATH_INFERENCE_PROVIDER names, otherwise the provider new sessions of the profile take
func (a *Agent) routeBy(r *run, settings *config.Config, read routing) (provider.Instance, provider.Route, error) {
	r.mu.Lock()
	name, model, c := r.provider, r.model, r.child
	r.mu.Unlock()
	if c != nil && c.place.runs != nil {
		route := *c.place.fixed
		route.Model = cmp.Or(model, route.Model)
		return c.place.runs.Instance(), route, nil
	}
	t := a.resolver().Expand(settings, providertarget.Target{Provider: cmp.Or(name, strings.TrimSpace(settings.GetString(agentconfig.Provider))),
		Model: cmp.Or(model, strings.TrimSpace(settings.GetString(agentconfig.Model)))})
	if t.Provider == "" {
		requested, _ := r.shell().Lookup(settings, "ICEBATH_INFERENCE_PROVIDER")
		if instance, ok := a.providers.Named(settings, strings.TrimSpace(requested)); ok {
			t.Provider = instance.ID
		} else {
			first, _, said, err := a.firstProvider(settings)
			if err != nil {
				return provider.Instance{}, provider.Route{}, err
			}
			if said != "" {
				a.tell(r, "✓ "+said)
			}
			t.Provider = first
		}
	}
	return a.resolver().At(settings, t, providertarget.Read(read))
}

// Instance of the provider of the id, the provider new sessions take for none, and the route of the model on it, read as the routing reads
// it
func (a *Agent) routeForBy(settings *config.Config, name, model string, read routing) (provider.Instance, provider.Route, error) {
	if name == "" {
		first, _, _, err := a.firstProvider(settings)
		if err != nil {
			return provider.Instance{}, provider.Route{}, err
		}
		name = first
	}
	return a.resolver().At(settings, providertarget.Target{Provider: name, Model: model}, providertarget.Read(read))
}

// Routing of a view of no session: everything read as it is kept, on the account the provider's choice gives
func (a *Agent) looking() routing {
	return routing(a.resolver().View(""))
}

// Provider of the profile with the id
func (a *Agent) provider(settings *config.Config, name string) (provider.Instance, bool) {
	return a.providers.Instance(settings, name)
}

// The provider and model a new session of the profile of the settings uses, resolved once, when the session is made, and kept by the
// session from then on: the provider its settings name, otherwise the one the profile's ICEBATH_INFERENCE_PROVIDER names, otherwise the
// first provider with credentials, found from what the profile keeps alone. The model its settings name, otherwise the provider's default.
// When that search added a provider found on this computer to the profile, the sentence that says so
func (a *Agent) firstProvider(settings *config.Config) (string, string, string, error) {
	model := strings.TrimSpace(settings.GetString(agentconfig.Model))
	choose := func(instance provider.Instance, said string) (string, string, string, error) {
		chosen := model
		if chosen == "" {
			chosen = a.models.Host().DefaultModel(settings, instance)
		}
		return instance.ID, chosen, said, nil
	}
	if instance, ok := a.providers.Instance(settings, strings.TrimSpace(settings.GetString(agentconfig.Provider))); ok {
		return choose(instance, "")
	}
	if requested := strings.ToLower(strings.TrimSpace(settings.Getenv("ICEBATH_INFERENCE_PROVIDER"))); requested != "" && requested != "auto" {
		if instance, ok := a.providers.Named(settings, requested); ok {
			return choose(instance, "")
		}
	}
	instance, said, err := a.credentials.First(settings, a.providers, a.transports.Factories())
	if err != nil {
		return "", "", "", err
	}
	return choose(instance, said)
}

// Fallback state of a session: the entries of its chain it tried, the one it runs on in place of its main model, and when the main one may
// be tried again
type failover struct {
	// Entries of the chain tried since the main model failed, by their keys
	tried map[string]bool
	// Route the session runs on while a fallback is active, empty while the main model is
	active   provider.Route
	instance provider.Instance
	// The main model failed this way, which the notices name
	primary provider.Route
	// The main model is not tried again before then, after a rate limit
	until time.Time
	// Rate limits in a row, which double the wait
	backoff int
	// Why the main model's provider wants a new sign-in, kept while the fallback the session moved to for it is active, so a turn that
	// fallback fails leads with it (primary.go). nil for any other move
	signIn *signInFailure
	// The main route could not be had as it was resolved, before any request went out: the next turn has it again as a request would and
	// stays on the fallback without a word while it still can't be had
	resolving bool
	// The provider of the active route shows the usage of a subscription plan, read as the route is taken so the words of a failed turn
	// are made under the run's lock without asking the provider registry
	plan bool
	// Reason of the failure that made the session look for a fallback and what its provider said, masked while the failing route's key was
	// known, which the switch line names once
	trigger provider.Reason
	said    string
	// Switch line a turn icebath started held back, shown once at the next turn a person sends while the fallback still runs, and whether
	// it names when the main model is tried again, said with the wait left as it is shown. Empty while none is held
	held      string
	heldCools bool
}

// Keeps the reason of a failure a fallback may follow and what its provider said, each secret given masked, for the switch line. A failure
// that is no provider's drops what an earlier one kept, so a switch never quotes an older error (upstream record_fallback_trigger)
func (r *run) noteTrigger(failure *provider.APIError, secrets ...string) {
	var reason provider.Reason
	said := ""
	if failure != nil {
		reason, said = agentfailure.ReasonOf(failure), agentfailure.Said(failure, secrets...)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.failover == nil {
		if failure == nil {
			return
		}
		r.failover = &failover{}
	}
	r.failover.trigger, r.failover.said = reason, said
}

// What the provider said of the failure a switch is made for, as noteTrigger kept it, read once by every switch: only a switch for a
// provider's failure of the reason kept quotes it, so a switch for an empty reply, a cut or a stall never quotes an older error (upstream
// fallback_trigger_text). r.mu held
func (f *failover) quoted(err error) string {
	reason, said := f.trigger, f.said
	f.trigger, f.said = "", ""
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.Own || said == "" || reason != agentfailure.ReasonOf(failure) {
		return ""
	}
	return said
}

// Whether the running turn is one icebath started itself, such as a background result or a notice that woke the session, rather than one a
// person sent. Most of them end silent and nobody watches them. r.mu held
func (r *run) woken(ctx context.Context) bool {
	if r.started != "" {
		return true
	}
	th := turningOf(ctx)
	return th != nil && th.notice
}

// Sentence of the switch line that says when the main model is tried again, after the wait
func retriedIn(wait time.Duration) string {
	return fmt.Sprintf(" Your main model is tried again in about %s, if it works by then.", strs.About(time.Duration(math.Ceil(wait.Seconds()))*
		time.Second))
}

// Shows the switch line a turn icebath started held back, once, as a turn a person sent starts while the fallback still runs, with the wait
// for the main model as it stands then, so a switch nobody saw is never one nobody is told of. A turn icebath started leaves it held, and
// restore drops it with the fallback once the main model is back (upstream surface_hidden_fallback)
func (a *Agent) discloseFallback(ctx context.Context, r *run, settings *config.Config, q queued) {
	if q.notice || q.started != "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f := r.failover
	if f == nil || f.held == "" {
		return
	}
	line, cools := f.held, f.heldCools
	f.held, f.heldCools = "", false
	if f.active.Model == "" {
		return
	}
	if left := time.Until(f.until); cools && left > 0 {
		line += retriedIn(left)
	}
	a.notify(r, line)
}

// Fallback state a turn that runs on another route starts from: the entries tried and the waits as they stand, no fallback active
func (f *failover) fresh() *failover {
	if f == nil {
		return nil
	}
	tried := map[string]bool{}
	for key := range f.tried {
		tried[key] = true
	}
	return &failover{tried: tried, backoff: f.backoff}
}

// Entries of the profile's fallback chain, each a provider of the profile and a model, read from the settings without asking any provider;
// none in safe mode
func (a *Agent) chain(settings *config.Config) []providertarget.Target {
	if settings.GetBool(launchconfig.SafeMode) {
		return nil
	}
	return a.resolver().Fallbacks(settings, settings.GetStringSlice(agentconfig.Fallbacks))
}

func routeKey(route provider.Route) string {
	return strings.ToLower(route.Provider) + "\x00" + route.Model + "\x00" + provider.RouteAddress(route.BaseURL)
}

// Route the session's next model call takes, for a request about to go out: the active fallback, otherwise the acting model of the mixture
// the reply goes through, otherwise the voice mode model of a turn the user spoke, otherwise the main model. A fallback comes first, so a
// reply whose acting model failed is asked again of the fallback and never of the model that failed. A turn the voice mode model runs sets
// the session's fallback state aside, so a fallback active here then is one the voice mode model fell to
func (a *Agent) current(r *run) (provider.Instance, provider.Route, error) {
	return a.currentBy(r, a.requesting(a.ctx, r))
}

// Route the session's next model call takes, resolved once for a step of a turn under the turn's context: every part of the step takes
// this route rather than resolving it again
func (a *Agent) step(ctx context.Context, r *run) (provider.Instance, provider.Route, error) {
	return a.currentBy(r, a.requesting(ctx, r))
}

// modelless says why a message can't reach a model in the session.
// The next call's route has no model, and no mixture acts.
// It is empty while a model is set, or while another error blocks the message.
func (a *Agent) modelless(r *run, settings *config.Config) string {
	if r.subagent() != nil || strings.TrimSpace(settings.GetString(agentconfig.MixtureActive)) != "" {
		return ""
	}
	instance, route, err := a.currentBy(r, a.viewing(r))
	if err != nil || route.Model != "" {
		return ""
	}
	return fmt.Sprintf("No model is set for %s, so your message was not sent.", instance.Label())
}

// Route the session's next model call takes, as current gives it, the account of its own route read as the routing reads it
func (a *Agent) currentBy(r *run, read routing) (provider.Instance, provider.Route, error) {
	if instance, route, ok := r.standing(); ok {
		return instance, route, nil
	}
	return a.routeBy(r, a.settings(r), read)
}

// Why the session's next model call runs where it does, as the session's record keeps it for viewers: a model of its fallback chain, the
// acting model of a mixture or the voice mode model. Empty while it runs on the route its own settings give
const (
	StandsFallback = "fallback"
	StandsMixture  = "mixture"
	StandsVoice    = "voice"
)

// Why the session's next model call runs on another route than its own settings give, one of the Stands words. Empty for its own
func (r *run) stands() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.failover != nil && r.failover.active.Model != "":
		return StandsFallback
	case r.mix != nil:
		return StandsMixture
	case r.voice != nil && r.voice.route.Model != "":
		return StandsVoice
	}
	return ""
}

// Route the session runs on now in place of the one its settings give: a model of its fallback chain, the acting model of a mixture, the
// voice mode model. false while it runs on the one its settings give
func (r *run) standing() (provider.Instance, provider.Route, bool) {
	r.mu.Lock()
	f, v, mix := r.failover, r.voice, r.mix
	r.mu.Unlock()
	if f != nil && f.active.Model != "" {
		return f.instance, f.active, true
	}
	if mix != nil {
		return mix.instance, mix.route, true
	}
	if v != nil && v.route.Model != "" {
		return v.instance, v.route, true
	}
	return provider.Instance{}, provider.Route{}, false
}

// Why a failure moves the session to its next fallback, as the clause of the switch line for its reason, empty when it doesn't: one no
// retry gets past that the classifier, or a plugin or hook over it, sends to another model, or one the retries did not fix (upstream
// should_fallback, and the fallback once retries are spent). A plugin's or hook's own call for a fallback is said as one, but for a limit
// or a want of credit, which name what the main model waits on
func fallbackReason(err error, exhausted bool) string {
	failure, ok := errors.AsType[*provider.APIError](err)
	// A relay's rate limit for a reply longer than the model allows repeats on any model, and the turn clamps the output cap for it
	if !ok || wrapped(failure) {
		return ""
	}
	// A plugin's or hook's decision not to fall back stands over every other
	if failure.Fallback != nil && !*failure.Fallback {
		return ""
	}
	reason := agentfailure.ReasonOf(failure)
	// A failure no classifier read is a want of credit by its status or its words
	billing := reason == provider.ReasonBilling || failure.Reason == "" && (failure.StatusCode == 402 || billingWords.MatchString(failure.Message))
	limited := reason == provider.ReasonRateLimit || reason == provider.ReasonUpstreamRateLimit
	switch {
	case billing:
		return billingReason
	case failure.Fallback != nil && !limited:
		return "a plugin called for it"
	case failure.Fallback != nil, exhausted, !failure.Retryable() && failure.FallsBack():
		return agentfailure.Switched(reason)
	}
	return ""
}

// Why a session falls back when its provider limits its requests
const limitedReason = "the provider is limiting requests"

// Whether the failure leaves the main model resting before it is tried again: a rate limit, its upstream's, or an account out of credit, as
// the provider or a sign-in tells it. A switch quotes the provider after its reason, so the reason is read by its start (upstream
// _RATE_LIMIT_FAILOVER_REASONS)
func resting(err error, reason string) bool {
	if strings.HasPrefix(reason, limitedReason) || strings.HasPrefix(reason, billingReason) || credentials.Limited(err) {
		return true
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false
	}
	switch agentfailure.ReasonOf(failure) {
	case provider.ReasonRateLimit, provider.ReasonUpstreamRateLimit, provider.ReasonBilling:
		return true
	}
	return false
}

// Moves the session onto the next entry of its fallback chain it has not tried since its main model failed, telling its windows; false
// when the chain is spent. Each entry is routed only as the session moves to it, so no provider of the chain is asked before it is needed,
// and one that would repeat the failure along the part of the backend it struck is skipped with the backend it repeats named. A rate
// limited main model, or one out of credit, waits out its reset, or a doubling wait, before it is tried again. A move off the main model for
// a sign-in a new one fixes keeps that failure with the fallback it moved to. The switch line names the reason, and quotes the provider
// when what noteTrigger kept is of this failure's reason. A turn icebath started itself holds the line for the next turn a person sends and
// only logs what it skipped, since most such turns end silent and an outage would post a line for each (upstream announce_fallback_switch)
func (a *Agent) failover(ctx context.Context, r *run, settings *config.Config, failed provider.Route, err error, reason string) bool {
	chain := a.chain(settings)
	var signIn *signInFailure
	failedOn, listed := a.provider(settings, failed.Provider)
	if listed {
		signIn = signInOf(err, failedOn)
	}
	scope, named := a.scopeOf(failed, failedOn, listed, err), a.routeWords(settings, failed)
	backend := backendOf(failed, failedOn, listed)
	limited := resting(err, reason)
	r.mu.Lock()
	f := r.failover
	if f == nil {
		f = &failover{}
		r.failover = f
	}
	if f.tried == nil {
		f.tried = map[string]bool{}
	}
	clause := reason
	if quoted := f.quoted(err); quoted != "" {
		clause += ": " + quoted
	}
	wake := r.woken(ctx)
	fromMain := f.active.Model == ""
	if fromMain {
		f.primary = failed
	}
	cooled := ""
	if limited && fromMain {
		reset, known := resetDelay(err)
		if stay := settings.GetDuration(agentconfig.FallbackStayPut); known && reset < stay {
			log.Info().Msgf("Rate limit resets in %.0f s (< %s=%.0f): staying on the primary", reset.Seconds(), agentconfig.FallbackStayPut,
				stay.Seconds())
			r.mu.Unlock()
			return false
		}
		wait := time.Duration(math.Min(60*math.Pow(2, float64(f.backoff)), maxCooldown.Seconds())) * time.Second
		if known {
			wait = reset
		}
		f.backoff++
		f.until = time.Now().Add(wait)
		cooled = retriedIn(wait)
	}
	f.tried[providertarget.Target{Provider: failed.Provider, Model: failed.Model}.Key()] = true
	r.mu.Unlock()
	skipped := func(line string) {
		if wake {
			log.Info().Str("session", r.sessionID()).Msgf("Not told on a turn icebath started: %s", line)
			return
		}
		a.tell(r, line)
	}
	for _, next := range chain {
		r.mu.Lock()
		seen := f.tried[next.Key()]
		f.tried[next.Key()] = true
		r.mu.Unlock()
		if seen {
			continue
		}
		// Routed under the turn's context, so a renewal it needs ends with the turn
		instance, route, err := a.resolver().Resolve(settings, next, providertarget.Read(a.requesting(ctx, r)))
		if err != nil {
			// A credential that can't be had is the entry's to fix, any other failure a setting of the chain that names something wrong
			if reroutes(err) {
				log.Debug().Str("session", r.sessionID()).Err(err).Msgf("Fallback entry %s/%s failed", next.Provider, next.Model)
			} else {
				log.Warn().Str("session", r.sessionID()).Err(err).Msgf("Fallback entry %s/%s is misconfigured and was skipped", next.Provider,
					next.Model)
			}
			skipped("⚠ Skipped the fallback model " + next.Model + " on " + a.providerTitle(settings, next.Provider) + ": " + strs.Full(err.Error()))
			continue
		}
		if provider.Skip(backendOf(route, instance, true), backend, scope) {
			skipped("⚠ Skipped the fallback model " + route.Model + " on " + instance.Label() + ": " + repeats(scope, named) + ".")
			continue
		}
		said := a.fallbackGuard(r, settings, route, failed)
		if said.skip {
			skipped(said.note)
			continue
		}
		plan := a.providers.Billing(route).Plan != ""
		line := fmt.Sprintf("⚠ Using the fallback model %s on %s, because %s can't be used: %s%s", route.Model, instance.Label(), named,
			strs.Sentence(clause), said.note)
		r.mu.Lock()
		f.active, f.instance, f.plan = route, instance, plan
		r.cx.tierCap, r.cx.probed = 0, 0
		if fromMain {
			f.signIn = signIn
		}
		f.held, f.heldCools = "", false
		if wake {
			f.held, f.heldCools = line, cooled != ""
			log.Info().Str("session", r.sessionID()).Msgf("Fallback switch held for the next turn a person sends: %s", line)
		} else {
			a.notify(r, line+cooled)
		}
		r.mu.Unlock()
		// The wires forget what they learned of the session on the route it left
		a.transports.Moved(r.sessionID())
		a.changed(r)
		return true
	}
	r.mu.Lock()
	if len(chain) > 0 && !limited {
		f.until = laterOf(f.until, time.Now().Add(exhaustedCooldown))
	}
	r.mu.Unlock()
	return false
}

// When the provider says the rate limit that refused the request ends: the wait it gave with the failure, the wait a sign-in the provider
// limited asked for, or when the first account of a provider whose every account waits out a limit frees up, otherwise the wait its message
// names
func resetDelay(err error) (time.Duration, bool) {
	if failure, ok := errors.AsType[*provider.APIError](err); ok && failure.RetryAfter > 0 {
		return failure.RetryAfter, true
	}
	if failure, ok := errors.AsType[*credentials.AuthError](err); ok && failure.RetryAfter > 0 {
		return failure.RetryAfter, true
	}
	if unready, ok := errors.AsType[*credentials.Unready](err); ok && !unready.Frees.IsZero() {
		return max(time.Until(unready.Frees), 0), true
	}
	if delay, ok := credentials.Delay(err.Error()); ok && delay > 0 {
		return delay, true
	}
	return 0, false
}

// Part of the failed backend a failure is evidence against: what the provider's refusal says, one model's for a limit that kept its route
// from being had, and the credential's for any other route that could not be had before a request went out. The address of the provider
// is the user's own as its kind reads before the provider's address is applied
func (a *Agent) scopeOf(failed provider.Route, instance provider.Instance, known bool, err error) provider.Scope {
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		own := instance.Own
		if !known {
			spec, found := a.providers.RouteSpec(failed)
			own = found && spec.Own()
		}
		return provider.ScopeOf(failure, own)
	}
	if credentials.Limited(err) {
		return provider.ScopeModel
	}
	return provider.ScopeCredential
}

// The backend a route of the provider reaches. Its kind counts as a vendor's only where the provider's kind leaves no address to the user,
// as the kind reads before the provider's own address is applied, so two servers of the user's own on one host are never two vendors
func backendOf(route provider.Route, instance provider.Instance, known bool) provider.Identity {
	identity := provider.IdentityOf(route)
	if known {
		identity.Vendor = !instance.Own
	}
	return identity
}

// A route in the words of a notice: its model on its provider, or as much of them as is known
func (a *Agent) routeWords(settings *config.Config, route provider.Route) string {
	switch {
	case route.Provider == "":
		return "your main model"
	case route.Model == "":
		return "your main model on " + a.providerTitle(settings, route.Provider)
	}
	return route.Model + " on " + a.providerTitle(settings, route.Provider)
}

// Why a fallback entry is skipped as the backend that failed, along the part of it the failure struck, to follow its model
func repeats(scope provider.Scope, named string) string {
	switch scope {
	case provider.ScopeCredential:
		return "it uses the same sign-in as " + named + ", which just failed"
	case provider.ScopeEndpoint:
		return "it is on the same server as " + named + ", which could not be reached"
	}
	return "it is the same model on the same server as " + named + ", which just failed"
}

// Puts the session back on its main model as a turn starts, once a fallback ran and any wait for the main one's rate limit is over. A main
// route that could not be had before any request went out is had again first, as a request has it: while it still can't be had the session
// stays on its fallback without a word, with what the main route fails with now. That routing runs under the context given, the turn's, so
// a renewal it needs ends with the turn
func (a *Agent) restore(ctx context.Context, r *run) {
	r.mu.Lock()
	f := r.failover
	if f == nil || time.Now().Before(f.until) {
		r.mu.Unlock()
		return
	}
	resolving := f.resolving && f.active.Model != ""
	if !resolving {
		r.failover = nil
	}
	r.mu.Unlock()
	if f.active.Model == "" {
		return
	}
	var (
		instance provider.Instance
		primary  provider.Route
		err      error
	)
	if resolving {
		instance, primary, err = a.routeBy(r, a.settings(r), a.requesting(ctx, r))
		var signIn *signInFailure
		if err != nil {
			signIn = signInOf(err, instance)
		}
		r.mu.Lock()
		current := r.failover == f
		switch {
		case !current:
		case err != nil && reroutes(err):
			f.signIn = signIn
		default:
			r.failover = nil
		}
		r.mu.Unlock()
		if !current || err != nil && reroutes(err) {
			return
		}
	} else {
		instance, primary, err = a.currentBy(r, a.viewing(r))
	}
	r.mu.Lock()
	r.cx.tierCap, r.cx.probed = 0, 0
	unseen := f.held != ""
	f.held, f.heldCools = "", false
	switch {
	case err != nil:
		// The main route fails the way the turn tells as it asks it
	case unseen || r.woken(ctx):
		// No line for a switch nobody saw, and none on a turn icebath started, which during an outage would come back, fail again and say
		// so at every wake (upstream announce_primary_restored)
		log.Info().Str("session", r.sessionID()).Bool("unseen", unseen).Msgf("Back on the main model %s/%s from the fallback %s/%s, not told",
			primary.Provider, primary.Model, f.active.Provider, f.active.Model)
	default:
		a.notify(r, fmt.Sprintf("✓ Back on your main model %s on %s, instead of the fallback %s on %s.", primary.Model, instance.Label(),
			f.active.Model, f.instance.Label()))
	}
	r.mu.Unlock()
	// The wires forget what they learned of the session on the fallback's route
	a.transports.Moved(r.sessionID())
	a.changed(r)
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

var (
	modelLine    = regexp.MustCompile(`(?m)^Model: .*$`)
	providerLine = regexp.MustCompile(`(?m)^Provider: .*$`)
)

// System prompt built for the main model with its last Model and Provider lines naming the route a fallback runs on, the rest unchanged
// so the provider's cache keeps it
func renamed(prompt string, route provider.Route) string {
	for _, line := range []struct {
		re    *regexp.Regexp
		label string
		value string
	}{{modelLine, "Model", route.Model}, {providerLine, "Provider", route.Provider}} {
		if line.value == "" {
			continue
		}
		if found := line.re.FindAllStringIndex(prompt, -1); len(found) > 0 {
			last := found[len(found)-1]
			prompt = prompt[:last[0]] + line.label + ": " + line.value + prompt[last[1]:]
		}
	}
	return prompt
}
