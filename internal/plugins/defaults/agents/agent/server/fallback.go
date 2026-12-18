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
	// exhaustedCooldown is the wait before retrying the primary model after a non-rate-limit failure exhausts the fallback chain.
	exhaustedCooldown = 5 * time.Second
	// maxCooldown is the maximum backoff duration for a rate-limited primary model.
	maxCooldown = 4 * time.Hour
)

// billingWords matches provider error messages indicating insufficient credits or billing limits.
var billingWords = lazyRegexp(`(?i)credits|insufficient funds|insufficient_quota|billing|quota exceeded|payment required|can only afford`)

// routing selects whether account resolution refreshes credentials or performs a read-only lookup.
type routing = providertarget.Read

// resolver returns the shared target resolver for all model lookups.
func (a *Agent) resolver() providertarget.Resolver {
	return providertarget.Resolver{Providers: a.providers, Credentials: a.credentials, Models: a.models.Host()}
}

// requesting returns a routing mode that refreshes credentials under ctx for an outgoing request.
func (a *Agent) requesting(ctx context.Context, r *run) routing {
	return routing(a.resolver().Seated(ctx, r.seat))
}

// viewing returns a read-only routing mode for inspecting the session's current account.
func (a *Agent) viewing(r *run) routing {
	return routing(a.resolver().Viewed(r.seat))
}

// route resolves the session's next provider instance and route using its current settings.
func (a *Agent) route(r *run) (provider.Instance, provider.Route, error) {
	return a.routeIn(r, a.settings(r))
}

// routeIn resolves the session's provider instance and route under the given settings.
func (a *Agent) routeIn(r *run, settings *config.Config) (provider.Instance, provider.Route, error) {
	return a.routeBy(r, settings, a.requesting(a.ctx, r))
}

// routeBy resolves the active provider and route for the session, falling back to ICEBATH_INFERENCE_PROVIDER or the profile default.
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

// routeForBy resolves a specific provider and model route, defaulting an empty provider to the profile's first available one.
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

// looking returns a read-only routing mode with no active session.
func (a *Agent) looking() routing {
	return routing(a.resolver().View(""))
}

// provider returns the provider instance with the given ID in the profile.
func (a *Agent) provider(settings *config.Config, name string) (provider.Instance, bool) {
	return a.providers.Instance(settings, name)
}

// firstProvider resolves the initial provider and model for a new session from settings, ICEBATH_INFERENCE_PROVIDER, or available credentials.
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

// failover tracks fallback chain state, cooldowns, and deferred switch notices for a session.
type failover struct {
	// Chain entries already tried since the primary model failed.
	tried map[string]bool
	// Active fallback route and instance, empty when using the primary model.
	active   provider.Route
	instance provider.Instance
	// Primary route that failed, used in status notices.
	primary provider.Route
	// Next allowed retry time for the primary model after rate limiting.
	until time.Time
	// Consecutive rate limits, used for exponential backoff.
	backoff int
	// Sign-in failure on the primary provider, preserved while running on a fallback (primary.go).
	signIn *signInFailure
	// True if the primary route failed during resolution before sending a request (retried silently on the next turn).
	resolving bool
	// True if the active provider uses a subscription plan, cached under the run lock.
	plan bool
	// Failure reason and redacted provider message from the triggering error.
	trigger provider.Reason
	said    string
	// Deferred switch notice from an automated turn, shown on the next user turn.
	held      string
	heldCools bool
}

// noteTrigger records the failure reason and redacted provider message for the next fallback switch notice (upstream record_fallback_trigger).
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

// quoted returns and clears the stored provider message if err matches the recorded trigger reason; r.mu must be held (upstream fallback_trigger_text).
func (f *failover) quoted(err error) string {
	reason, said := f.trigger, f.said
	f.trigger, f.said = "", ""
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.Own || said == "" || reason != agentfailure.ReasonOf(failure) {
		return ""
	}
	return said
}

// woken reports whether the current turn was initiated automatically rather than by a user; r.mu must be held.
func (r *run) woken(ctx context.Context) bool {
	if r.started != "" {
		return true
	}
	th := turningOf(ctx)
	return th != nil && th.notice
}

// retriedIn formats the cooldown notice for when the primary model will be tried again.
func retriedIn(wait time.Duration) string {
	return fmt.Sprintf(" Your main model will be tried again in about %s.", strs.About(time.Duration(math.Ceil(wait.Seconds()))*
		time.Second))
}

// discloseFallback displays any deferred fallback switch notice at the start of the next user turn (upstream surface_hidden_fallback).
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

// fresh returns a copy of f with tried entries and backoff preserved, but no active fallback.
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

// chain returns the configured fallback chain targets, or nil in safe mode.
func (a *Agent) chain(settings *config.Config) []providertarget.Target {
	if settings.GetBool(launchconfig.SafeMode) {
		return nil
	}
	return a.resolver().Fallbacks(settings, settings.GetStringSlice(agentconfig.Fallbacks))
}

// Chained returns how many fallback models runs under settings fall back to when their model fails (runner.Chainer).
func (d Driver) Chained(settings *config.Config) int {
	return len(d.Agent.chain(settings))
}

func routeKey(route provider.Route) string {
	return strings.ToLower(route.Provider) + "\x00" + route.Model + "\x00" + provider.RouteAddress(route.BaseURL)
}

// current returns the active route for the session's next model call (fallback, mixture, voice, or primary).
func (a *Agent) current(r *run) (provider.Instance, provider.Route, error) {
	return a.currentBy(r, a.requesting(a.ctx, r))
}

// step resolves the route once at the start of a turn step.
func (a *Agent) step(ctx context.Context, r *run) (provider.Instance, provider.Route, error) {
	return a.currentBy(r, a.requesting(ctx, r))
}

// modelless returns an error message if no model is configured for the session's next call.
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

// currentBy resolves the active route using the given routing mode.
func (a *Agent) currentBy(r *run, read routing) (provider.Instance, provider.Route, error) {
	if instance, route, ok := r.standing(); ok {
		return instance, route, nil
	}
	return a.routeBy(r, a.settings(r), read)
}

// Override indicators describing why a session is using a non-primary route.
const (
	StandsFallback = "fallback"
	StandsMixture  = "mixture"
	StandsVoice    = "voice"
)

// Route override reason for the active route, or empty if using the primary route.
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

// standing returns the active override provider and route, if any.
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

// fallbackReason returns the switch notice clause if err should trigger a fallback, or empty otherwise (upstream should_fallback).
func fallbackReason(err error, exhausted bool) string {
	failure, ok := errors.AsType[*provider.APIError](err)
	// Relay output-length limits are handled by clamping max tokens rather than switching models.
	if !ok || wrapped(failure) {
		return ""
	}
	// An explicit plugin or hook decision not to fall back takes precedence.
	if failure.Fallback != nil && !*failure.Fallback {
		return ""
	}
	reason := agentfailure.ReasonOf(failure)
	// Treat uncategorized 402 or billing-keyword errors as billing failures.
	billing := reason == provider.ReasonBilling || failure.Reason == "" && (failure.StatusCode == 402 || billingWords().MatchString(failure.Message))
	limited := reason == provider.ReasonRateLimit || reason == provider.ReasonUpstreamRateLimit
	switch {
	case billing:
		return billingReason
	case failure.Fallback != nil && !limited:
		return "a plugin requested fallback"
	case failure.Fallback != nil, exhausted, !failure.Retryable() && failure.FallsBack():
		return agentfailure.Switched(reason)
	}
	return ""
}

// limitedReason is the switch clause prefix for rate-limit failovers.
const limitedReason = "the provider is limiting requests"

// resting reports whether the failure requires a cooldown before retrying the primary model (upstream _RATE_LIMIT_FAILOVER_REASONS).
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

// failover advances to the next untried, non-redundant fallback target and notifies the session (upstream announce_fallback_switch).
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
			log.Info().Msgf("Rate limit resets in %.0f s (< %s=%.0f): staying on primary", reset.Seconds(), agentconfig.FallbackStayPut,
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
			log.Info().Str("session", r.sessionID()).Msgf("Suppressed notice on automated turn: %s", line)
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
		// Resolve under the turn context so credential refreshes cancel with the turn.
		instance, route, err := a.resolver().Resolve(settings, next, providertarget.Read(a.requesting(ctx, r)))
		if err != nil {
			// Credential errors are transient. Other errors indicate a misconfigured fallback entry.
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
			log.Info().Str("session", r.sessionID()).Msgf("Fallback switch held until next user turn: %s", line)
		} else {
			a.notify(r, line+cooled)
		}
		r.mu.Unlock()
		// Clear transport state associated with the previous route.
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

// resetDelay extracts the rate-limit cooldown duration from err if available.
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

// scopeOf determines whether a failure implicates the credential, endpoint, or model.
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

// backendOf returns the provider identity, clearing Vendor when the provider uses a user-configured endpoint.
func backendOf(route provider.Route, instance provider.Instance, known bool) provider.Identity {
	identity := provider.IdentityOf(route)
	if known {
		identity.Vendor = !instance.Own
	}
	return identity
}

// routeWords formats a route as "<model> on <provider>" for user notices.
func (a *Agent) routeWords(settings *config.Config, route provider.Route) string {
	switch {
	case route.Provider == "":
		return "your main model"
	case route.Model == "":
		return "your main model on " + a.providerTitle(settings, route.Provider)
	}
	return route.Model + " on " + a.providerTitle(settings, route.Provider)
}

// repeats explains why a fallback target is skipped because it shares the failing scope.
func repeats(scope provider.Scope, named string) string {
	switch scope {
	case provider.ScopeCredential:
		return "it uses the same sign-in as " + named + ", which just failed"
	case provider.ScopeEndpoint:
		return "it is on the same server as " + named + ", which could not be reached"
	}
	return "it is the same model on the same server as " + named + ", which just failed"
}

// restore returns the session to its primary model once the fallback cooldown expires.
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
		// The upcoming turn surfaces the primary route error.
	case unseen || r.woken(ctx):
		// Suppress restore notices for unseen switches or automated turns (upstream announce_primary_restored).
		log.Info().Str("session", r.sessionID()).Bool("unseen", unseen).Msgf("Restored main model %s/%s from fallback %s/%s (notice suppressed)",
			primary.Provider, primary.Model, f.active.Provider, f.active.Model)
	default:
		a.notify(r, fmt.Sprintf("✓ Back on your main model %s on %s, instead of the fallback %s on %s.", primary.Model, instance.Label(),
			f.active.Model, f.instance.Label()))
	}
	r.mu.Unlock()
	// Clear transport state associated with the fallback route.
	a.transports.Moved(r.sessionID())
	a.changed(r)
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// The Model and Provider lines of a system prompt.
var (
	modelLine    = lazyRegexp(`(?m)^Model: .*$`)
	providerLine = lazyRegexp(`(?m)^Provider: .*$`)
)

// renamed updates the trailing Model and Provider lines in the system prompt for an active fallback without invalidating earlier cache prefixes.
func renamed(prompt string, route provider.Route) string {
	for _, line := range []struct {
		re    *regexp.Regexp
		label string
		value string
	}{{modelLine(), "Model", route.Model}, {providerLine(), "Provider", route.Provider}} {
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
