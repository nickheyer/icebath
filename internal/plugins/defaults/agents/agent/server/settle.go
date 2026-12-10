package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/ladder"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the recovery rungs of a turn tried so far on its failed model calls, read and written by the turn's goroutine alone
type recoveryState struct {
	// Output cap the next request takes after a refusal named what the account's credit covers, 0 for none
	afford int
	// The cap was lowered for the credit once in this call, so a second such refusal is the account out of credit
	afforded bool
	// Routes whose model refused image content, by routeKey, sent no images for the rest of the session
	noImages map[string]bool
	// Routes whose image the provider could not read in this call, by routeKey, sent no images for the rest of the call
	corrupt map[string]bool
	// Routes the reasoning rung ran for in this call, by routeKey
	reasoned map[string]bool
	// The route's pooled connections were dropped once in this call
	rebuilt bool
	// A fallback model took over after a safety refusal, so the reply being continued is not continued on it
	refiled bool
	// Routes whose account key was looked at for characters that are not plain text, by routeKey
	keyed map[string]bool
}

// begin starts the rungs over for a new call, keeping what holds for the session
func (s *recoveryState) begin() {
	s.afford, s.afforded, s.rebuilt = 0, false, false
	clear(s.corrupt)
	clear(s.reasoned)
}

// takeAfford gives the cap the account's credit covers once, never above the cap asked, and otherwise the cap asked
func (s *recoveryState) takeAfford(cap int) int {
	afford := s.afford
	if afford <= 0 {
		return cap
	}
	s.afford = 0
	if cap > 0 && cap < afford {
		return cap
	}
	return afford
}

func addKey(set *map[string]bool, key string) {
	if *set == nil {
		*set = map[string]bool{}
	}
	(*set)[key] = true
}

// Why a session falls back after the rung that changed its request was spent
const refusedAgain = "the provider refused the request again"

// Why a session falls back at once for a failure its retries rarely mend in time
const (
	unansweredReason = "the provider did not answer in time"
	overloadedReason = "the provider is overloaded"
	emptyReason      = "the provider sent back an empty reply"
)

// reasonOf is the classifier's reason, or for a failure no classifier read, the one its status and kind imply
func reasonOf(failure *provider.APIError) provider.Reason {
	if failure.Reason != "" {
		return failure.Reason
	}
	switch {
	case failure.StatusCode == 402 || failure.Kind == provider.ErrQuota:
		return provider.ReasonBilling
	case failure.Kind == provider.ErrRateLimit:
		return provider.ReasonRateLimit
	case failure.Kind == provider.ErrServer && overloaded(failure):
		return provider.ReasonOverloaded
	case failure.Kind == provider.ErrServer:
		return provider.ReasonServerError
	case failure.Kind == provider.ErrNetwork:
		return provider.ReasonTimeout
	case failure.Kind == provider.ErrEmptyResponse:
		return provider.ReasonEmpty
	}
	return ""
}

// A failure a call gave up on before its retries ran out, for the session to move to its fallback model at once
type eagerly struct {
	err    error
	reason string
}

func (e *eagerly) Error() string { return e.err.Error() }

func (e *eagerly) Unwrap() error { return e.err }

// triesOf is the tries a call made before it gave the failure up, 0 for a failure no call gave up
func triesOf(err error) int {
	if spent, ok := errors.AsType[*exhausted](err); ok {
		return spent.tries
	}
	return 0
}

// eager is why the session falls back at once rather than retry (upstream route_classified_error), empty to keep retrying
func (a *Agent) eager(r *run, settings *config.Config, instance provider.Instance, failure *provider.APIError, attempt int) string {
	if failure == nil || failure.Fallback != nil && !*failure.Fallback || wrapped(failure) {
		return ""
	}
	var reason string
	switch why := reasonOf(failure); {
	case why == provider.ReasonUpstreamRateLimit:
		// No credential of the aggregator mends a limit its upstream set
		reason = limitedReason
	case why == provider.ReasonRateLimit || why == provider.ReasonBilling:
		// The pool rotates to another credential that can take the request before any fallback
		if a.credentials != nil && a.credentials.Rotates(instance) {
			return ""
		}
		reason = limitedReason
		if why == provider.ReasonBilling {
			reason = billingReason
		}
	case why == provider.ReasonTimeout && attempt >= 1:
		reason = unansweredReason
	case why == provider.ReasonOverloaded && attempt >= 1:
		reason = overloadedReason
	case why == provider.ReasonEmpty:
		reason = emptyReason
	default:
		return ""
	}
	if !a.fallbackLeft(r, settings) {
		return ""
	}
	return reason
}

// eagerWords is the line told as the session falls back at once (upstream _eager_fallback_status)
func eagerWords(failure *provider.APIError, upstream bool) string {
	switch why := reasonOf(failure); {
	case upstream:
		return "⚠ " + cmp.Or(failure.Upstream, "The provider behind the aggregator") + " is limiting requests for the model, so a fallback model " +
			"takes over."
	case why == provider.ReasonBilling && failure.Unverified:
		return "⚠ The provider says the account is out of credit or usage, though it sends the same words when its content filter refuses " +
			"a request, so a fallback model takes over."
	case why == provider.ReasonBilling:
		return "⚠ The account is out of credit or usage, so a fallback model takes over."
	case why == provider.ReasonTimeout:
		return "⚠ The provider can't be reached, so a fallback model takes over."
	case why == provider.ReasonOverloaded:
		return "⚠ The provider is overloaded, so a fallback model takes over."
	case why == provider.ReasonEmpty:
		return "⚠ The provider sent back an empty reply, so a fallback model takes over."
	}
	return "⚠ The provider is limiting requests, so a fallback model takes over."
}

// wrapped reports a rate limit a relay sent for a reply longer than the model allows, which only the output cap mends
func wrapped(failure *provider.APIError) bool {
	if failure == nil || reasonOf(failure) != provider.ReasonRateLimit {
		return false
	}
	_, ok := models.OutputBudget(failure.Message)
	return ok
}

// backoff waits out a retry with the line shown, ending early with the context's error or with errSteered for guidance the turn can take
func (a *Agent) backoff(ctx context.Context, r *run, wait time.Duration, line string, steerable bool) error {
	if wait <= 0 {
		return ctx.Err()
	}
	defer r.waiting("")
	steered := false
	if _, err := ladder.Wait(ctx, wait, func(time.Duration) bool {
		if steerable && r.guided() {
			steered = true
			return false
		}
		r.waiting(line)
		return true
	}); err != nil {
		return err
	}
	if steered {
		return errSteered
	}
	return nil
}

// emptyWait is the wait before a retry of an empty reply: 5 s doubling up to 2 min, with up to half again at random
func emptyWait(attempt int) time.Duration {
	delay := min(5*time.Second<<min(attempt, 10), 2*time.Minute)
	return delay + time.Duration(rand.Float64()*0.5*float64(delay))
}

// connectFailed reports a connection that never opened: a dial refused or timed out, a name unresolved, a proxy that would not connect
func connectFailed(err error) bool {
	if transport.Phase(err) == transport.PhaseConnect {
		return true
	}
	if _, ok := errors.AsType[*net.DNSError](err); ok {
		return true
	}
	op, ok := errors.AsType[*net.OpError](err)
	return ok && (op.Op == "dial" || op.Op == "proxyconnect")
}

// rebuild drops the route's pooled connections once in a call whose retries a network failure spent, so its tries start over on new ones
// (upstream _rebuild_primary_once). deferred is true once the fallback chain was tried
func (a *Agent) rebuild(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route, err error,
	tries int, deferred, steerable bool) (bool, error) {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok, r.recovery.rebuilt, failure.StatusCode != 0, reasonOf(failure) != provider.ReasonTimeout && !connectFailed(err):
		return false, nil
	case instance.Spec.Aggregator, r.stands() == StandsFallback:
		return false, nil
	case !deferred && connectFailed(err) && a.fallbackLeft(r, settings):
		// New connections to an address that does not answer fail the same way, so a fallback model goes first
		return false, nil
	case !a.transports.Rebuild(route):
		return false, nil
	}
	r.recovery.rebuilt = true
	// A fresh round of tries, with the fallback chain open to it again
	r.mu.Lock()
	if f := r.failover; f != nil {
		f.tried = nil
	}
	r.mu.Unlock()
	wait := time.Duration(min(3+max(tries, 0), 8)) * time.Second
	label := cmp.Or(a.providerTitle(settings, route.Provider), "The provider")
	a.tell(r, fmt.Sprintf("%s kept failing on the network, so icebath opened new connections to it and tries again in %s.", label,
		strs.Span(wait)))
	log.Warn().Str("session", r.sessionID()).Str("provider", route.Provider).Str("model", route.Model).Int("wait", int(wait.Seconds())).
		Msgf("Network failure on the provider after every retry, so its pooled connections were dropped before one more round of tries: %s", err)
	return true, a.backoff(ctx, r, wait, fmt.Sprintf("⏳ Trying %s again on new connections.", label), steerable)
}

// afford lowers the next request's cap once in a call to what a refusal for credit says the credit covers (upstream
// _clamp_to_affordable_budget)
func (a *Agent) afford(r *run, err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || r.recovery.afforded || reasonOf(failure) != provider.ReasonBilling {
		return false
	}
	limit, ok := credentials.Affordable(failure.Message)
	if !ok {
		limit, ok = credentials.Affordable(err.Error())
	}
	if !ok {
		return false
	}
	r.recovery.afforded, r.recovery.afford = true, limit
	a.tell(r, fmt.Sprintf("The account's credit covers fewer output tokens than asked, so the reply is held to %s tokens. Trying again.",
		strs.Thousands(r.recovery.afford)))
	log.Info().Str("session", r.sessionID()).Int("max_tokens", r.recovery.afford).Msg("Credit-limited refusal: trying once more with a lower output cap")
	return true
}

// spent reports a refusal its rung already mended once, so a fallback model takes it (upstream shrink_spent, reasoning_spent)
func (a *Agent) spent(r *run, route provider.Route, failure *provider.APIError) bool {
	if failure == nil || failure.Fallback != nil && !*failure.Fallback {
		return false
	}
	switch {
	case contexts.Refused(failure, contexts.Load{}) == contexts.ImageTooLarge:
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.cx.shrink > 0
	case reasoningMandatory(failure):
		return r.recovery.reasoned[routeKey(route)]
	}
	return false
}

// reshapes reports a refusal a rung of the turn changes the request for, which the call hands back at once rather than sending again
func reshapes(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false
	}
	refused, corrupt := transport.ImagesRefused(err)
	return wrapped(failure) || refused || corrupt || failure.Reason == provider.ReasonImageCorrupt || toolImagesRefused(err) ||
		reasoningMandatory(err) || contexts.Refused(failure, contexts.Load{}) == contexts.ImageTooLarge
}

// imageRefusal mends a refusal of the request's images (upstream recover_before_classification), only for a request that carried any
func (a *Agent) imageRefusal(r *run, route provider.Route, err error, request []*sessionsv1.Message) bool {
	failure, _ := errors.AsType[*provider.APIError](err)
	refused, corrupt := transport.ImagesRefused(err)
	corrupt = corrupt || failure != nil && failure.Reason == provider.ReasonImageCorrupt
	carries := slices.ContainsFunc(request, func(m *sessionsv1.Message) bool { return len(m.GetMedia()) > 0 })
	// A picture the server could not read is left out alone, so the request is sent again only while it holds one
	pictured := slices.ContainsFunc(request, func(m *sessionsv1.Message) bool {
		return slices.ContainsFunc(m.GetMedia(), func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
	})
	key := routeKey(route)
	switch {
	case corrupt && !pictured:
		log.Info().Str("session", r.sessionID()).Msg("Image-corrupt recovery: the request carried no images to leave out, so the refusal stands")
		return false
	case corrupt:
		// An image that could not be read says nothing of the model, so nothing is learned and the next call sends images again
		addKey(&r.recovery.corrupt, key)
		a.tell(r, "⚠ The provider could not read an image of the request, so the request goes without its images. Trying again.")
		return true
	case refused && carries && !r.recovery.noImages[key]:
		addKey(&r.recovery.noImages, key)
		a.tell(r, "⚠ The provider refused image content for "+cmp.Or(route.Model, "the model")+", so requests to it send text only. The images "+
			"stay in the session. Trying again.")
		return true
	}
	return false
}

// imageless is the request's messages without images for a route that refused them or whose image could not be read in this call
func (r *run) imageless(route provider.Route, messages []*sessionsv1.Message) []*sessionsv1.Message {
	switch key := routeKey(route); {
	case r.recovery.noImages[key]:
		return contexts.WithoutMedia(messages)
	case r.recovery.corrupt[key]:
		return contexts.WithoutImages(messages)
	}
	return messages
}

// plainKey tells once for each route that its account key held characters that are not plain text (upstream
// _repair_transport_credentials)
func (a *Agent) plainKey(r *run, instance provider.Instance, route provider.Route) {
	key := routeKey(route)
	if a.credentials == nil || r.recovery.keyed[key] {
		return
	}
	addKey(&r.recovery.keyed, key)
	// The route carries the key with those characters left out, so the credential is read for the key as it was saved
	carried, ok := a.credentials.Credential(a.credentials.Carried(instance, route))
	if _, stripped := credentials.ASCIIKey(carried.APIKey); ok && stripped {
		a.tell(r, "⚠ The API key held characters that are not plain text, likely from a copy and paste, so they were left out. If the provider "+
			"still refuses it, copy the key again.")
	}
}

// vendorPrefix names the listed id a bare model id refused with 404 likely lost its vendor prefix from (upstream
// _missing_vendor_prefix_suggestion)
func (a *Agent) vendorPrefix(ctx context.Context, settings *config.Config, route provider.Route, failure *provider.APIError) string {
	if failure == nil || failure.StatusCode != 404 {
		return ""
	}
	model := strings.TrimSpace(route.Model)
	found := a.prefixed(ctx, settings, route, model)
	if found == "" {
		return ""
	}
	return fmt.Sprintf("%s is not a model id %s knows, as it lacks its vendor prefix. Did you mean %s? Pick it with /model.", model,
		cmp.Or(a.providerTitle(settings, route.Provider), "the provider"), found)
}

// dropCarried drops the replayed blobs the provider refused from the stored replies, so no request sends them again after a restart
func (a *Agent) dropCarried(ctx context.Context, store sessions.Store, r *run, route provider.Route, digests []string) {
	key, drop, ok := a.transports.Drop(route, digests)
	if !ok || store == nil {
		return
	}
	id := r.sessionID()
	dropped, err := store.ShedCarriers(ctx, id, math.MaxInt64, key, drop)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("The replayed items the provider refused could not be dropped from the stored replies")
		return
	}
	if dropped > 0 {
		log.Info().Str("session", id).Str("carrier", key).Int("rows", dropped).Int("items", len(digests)).
			Msg("Dropped the replayed items the provider refused from the stored replies")
	}
}

// attemptFailed logs a failed attempt of a call, naming one no retry follows (upstream log_api_error_attempt)
func (a *Agent) attemptFailed(r *run, route provider.Route, request *provider.Request, failure *provider.APIError, attempt, retries int,
	retried bool, took time.Duration) {
	if failure == nil {
		return
	}
	tried := fmt.Sprintf("attempt %d/%d", attempt+1, max(retries, attempt+1))
	if !retried {
		tried += ", not retryable"
	}
	model := route.Model
	messages := 0
	if request != nil {
		model, messages = cmp.Or(request.Model, model), len(request.Messages)
	}
	event := log.Warn().Str("session", r.sessionID()).Str("provider", route.Provider).Str("model", model).Str("endpoint", route.Shown()).
		Str("reason", string(failure.Reason)).Str("kind", string(failure.Kind)).Int("status", failure.StatusCode).Int("messages", messages).
		Str("elapsed", strconv.FormatFloat(took.Seconds(), 'f', 2, 64)+"s")
	if failure.StatusCode > 0 && failure.StatusCode < 500 && len(failure.Body) > 0 {
		if body, err := json.Marshal(failure.Body); err == nil {
			event = event.Str("details", strs.Head(string(body), 300))
		}
	}
	if reasonOf(failure) == provider.ReasonEmpty {
		event = event.Str("hint", failureHint(failure, took))
	}
	event.Msgf("API call failed (%s): %s", tried, strs.Head(strings.Join(strings.Fields(failure.Error()), " "), 500))
}

// failureHint is what an empty reply's status and time suggest of its cause (upstream _failure_hint_for)
func failureHint(failure *provider.APIError, took time.Duration) string {
	code := failure.StatusCode
	if code == 0 {
		if n, err := strconv.Atoi(strings.TrimSpace(failure.Code)); err == nil {
			code = n
		}
	}
	seconds := took.Seconds()
	switch {
	case code == 524:
		return fmt.Sprintf("a gateway timed out waiting for the provider (524, %.0fs)", seconds)
	case code == 504:
		return fmt.Sprintf("a gateway timed out (504, %.0fs)", seconds)
	case code == 429:
		return "the provider is limiting requests (429)"
	case code == 500 || code == 502:
		return fmt.Sprintf("the provider had a server error (%d, %.0fs)", code, seconds)
	case code == 503 || code == 529:
		return fmt.Sprintf("the provider is overloaded (%d)", code)
	case code != 0:
		return fmt.Sprintf("the provider failed (code %d, %.0fs)", code, seconds)
	case seconds < 10:
		return fmt.Sprintf("a fast answer (%.1fs), likely a rate limit", seconds)
	case seconds > 60:
		return fmt.Sprintf("a slow answer (%.0fs), likely a timeout upstream", seconds)
	}
	return fmt.Sprintf("answered in %.1fs", seconds)
}

// A refused request with more messages or tokens than these is too large to keep in the session (upstream #1630)
const (
	oversizedMessages = 80
	oversizedTokens   = 50_000
	oversizedNotice   = "This message failed as too large for the model, so it was left out of the conversation. Run /compress or start a new " +
		"session with /new."
)

// oversized reports a turn ending on a 400 nothing mended for a request too large to keep, which only grows the session and fails again:
// one the call gave back unretried, its rungs spent, never one that outlasted its retries
func (a *Agent) oversized(r *run, err error) bool {
	refused, ok := errors.AsType[*refusedCall](err)
	if !ok || refused.failure == nil {
		return false
	}
	if failure := refused.failure; failure.StatusCode != 400 || failure.Compressible() || failure.Kind == provider.ErrContentFilter {
		return false
	}
	r.mu.Lock()
	sent := r.sent
	r.mu.Unlock()
	if sent == nil || sent.request == nil {
		return false
	}
	return len(sent.request.Messages) > oversizedMessages ||
		requestTokens(r.pricing(), nil, sent.request.Messages, sent.request.Tools) > oversizedTokens
}
