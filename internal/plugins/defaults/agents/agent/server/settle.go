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

// recoveryState tracks per-call and per-session error recovery state on the turn goroutine.
type recoveryState struct {
	// Output token cap reduced to fit available credit (0 if unset).
	afford int
	// True once afford clamped output tokens in this call.
	afforded bool
	// Routes where image inputs were refused for the rest of the session, keyed by routeKey.
	noImages map[string]bool
	// Routes where corrupt images were stripped for the current call, keyed by routeKey.
	corrupt map[string]bool
	// Routes where reasoning effort recovery already ran in this call, keyed by routeKey.
	reasoned map[string]bool
	// True once pooled connections were rebuilt in this call.
	rebuilt bool
	// True after failover from a content-filter refusal to prevent continuation.
	refiled bool
	// Routes checked for non-ASCII API key characters, keyed by routeKey.
	keyed map[string]bool
}

// begin resets per-call recovery flags while preserving session-scoped state.
func (s *recoveryState) begin() {
	s.afford, s.afforded, s.rebuilt = 0, false, false
	clear(s.corrupt)
	clear(s.reasoned)
}

// takeAfford consumes the credit-clamped output token cap once, bounded by cap.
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

// refusedAgain is the failover reason after request-shaping retries are exhausted.
const refusedAgain = "the provider refused the request again"

// Failover reasons for failures where retries rarely succeed quickly.
const (
	unansweredReason = "the provider did not answer in time"
	overloadedReason = "the provider is overloaded"
	emptyReason      = "the provider sent back an empty reply"
)

// reasonOf returns the classified failure reason, or infers one from status code and error kind.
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

// eagerly wraps an error that triggered immediate failover before retries were exhausted.
type eagerly struct {
	err    error
	reason string
}

func (e *eagerly) Error() string { return e.err.Error() }

func (e *eagerly) Unwrap() error { return e.err }

// triesOf returns the attempt count from an exhausted error, or 0.
func triesOf(err error) int {
	if spent, ok := errors.AsType[*exhausted](err); ok {
		return spent.tries
	}
	return 0
}

// eager returns a failover reason when failure should fail over immediately instead of retrying.
func (a *Agent) eager(r *run, settings *config.Config, instance provider.Instance, failure *provider.APIError, attempt int) string {
	if failure == nil || failure.Fallback != nil && !*failure.Fallback || wrapped(failure) {
		return ""
	}
	var reason string
	switch why := reasonOf(failure); {
	case why == provider.ReasonUpstreamRateLimit:
		// Aggregator credentials cannot bypass upstream rate limits.
		reason = limitedReason
	case why == provider.ReasonRateLimit || why == provider.ReasonBilling:
		// Credential pools rotate to another key before falling back.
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

// eagerWords formats the user-facing notice when failing over immediately.
func eagerWords(failure *provider.APIError, upstream bool) string {
	switch why := reasonOf(failure); {
	case upstream:
		return "⚠ " + cmp.Or(failure.Upstream, "The provider behind the aggregator") + " is limiting requests for the model, so a fallback model " +
			"takes over."
	case why == provider.ReasonBilling && failure.Unverified:
		return "⚠ The provider reports the account is out of credit or usage, though it sends the same message when its content filter refuses " +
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

// wrapped reports whether failure is a rate-limit error caused by an oversized output token budget.
func wrapped(failure *provider.APIError) bool {
	if failure == nil || reasonOf(failure) != provider.ReasonRateLimit {
		return false
	}
	_, ok := models.OutputBudget(failure.Message)
	return ok
}

// backoff waits for wait while updating activity with line, aborting early on context cancel or steerable input.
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

// emptyWait computes exponential backoff with jitter for empty-response retries (5s to 2m with up to 50% jitter).
func emptyWait(attempt int) time.Duration {
	delay := min(5*time.Second<<min(attempt, 10), 2*time.Minute)
	return delay + time.Duration(rand.Float64()*0.5*float64(delay))
}

// connectFailed reports whether err occurred before establishing a connection (connect, DNS, dial, or proxy).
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

// rebuild drops pooled connections once after network retries exhaust and resets failover state.
func (a *Agent) rebuild(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route, err error,
	tries int, deferred, steerable bool) (bool, error) {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok, r.recovery.rebuilt, failure.StatusCode != 0, reasonOf(failure) != provider.ReasonTimeout && !connectFailed(err):
		return false, nil
	case instance.Spec.Aggregator, r.stands() == StandsFallback:
		return false, nil
	case !deferred && connectFailed(err) && a.fallbackLeft(r, settings):
		// Try fallback models before rebuilding connections when the primary address fails to connect.
		return false, nil
	case !a.transports.Rebuild(route):
		return false, nil
	}
	r.recovery.rebuilt = true
	// Reset failover chain for a fresh retry round.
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
		Msgf("Network failure persisted after retries; rebuilt connection pool for another round: %s", err)
	return true, a.backoff(ctx, r, wait, fmt.Sprintf("⏳ Trying %s again on new connections.", label), steerable)
}

// afford clamps the next request's max_tokens once to the affordable credit limit reported in a billing refusal.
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
	a.tell(r, fmt.Sprintf("The account's credit covers fewer output tokens than requested, so the reply is capped at %s tokens. Trying again.",
		strs.Thousands(r.recovery.afford)))
	log.Info().Str("session", r.sessionID()).Int("max_tokens", r.recovery.afford).Msg("Credit-limited refusal: trying once more with a lower output cap")
	return true
}

// spent reports whether request-shaping recovery has already been attempted for this refusal.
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

// reshapes reports whether err can be handled immediately by modifying the request rather than retrying unchanged.
func reshapes(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false
	}
	refused, corrupt := transport.ImagesRefused(err)
	return wrapped(failure) || refused || corrupt || failure.Reason == provider.ReasonImageCorrupt || toolImagesRefused(err) ||
		reasoningMandatory(err) || contexts.Refused(failure, contexts.Load{}) == contexts.ImageTooLarge
}

// imageRefusal strips corrupt or unsupported images from request and records session-level suppression if needed.
func (a *Agent) imageRefusal(r *run, route provider.Route, err error, request []*sessionsv1.Message) bool {
	failure, _ := errors.AsType[*provider.APIError](err)
	refused, corrupt := transport.ImagesRefused(err)
	corrupt = corrupt || failure != nil && failure.Reason == provider.ReasonImageCorrupt
	carries := slices.ContainsFunc(request, func(m *sessionsv1.Message) bool { return len(m.GetMedia()) > 0 })
	// Only strip corrupt images when the request actually contains image media.
	pictured := slices.ContainsFunc(request, func(m *sessionsv1.Message) bool {
		return slices.ContainsFunc(m.GetMedia(), func(media *sessionsv1.Media) bool { return strings.HasPrefix(media.GetMimeType(), "image/") })
	})
	key := routeKey(route)
	switch {
	case corrupt && !pictured:
		log.Info().Str("session", r.sessionID()).Msg("Image-corrupt recovery: request had no images to omit; keeping refusal")
		return false
	case corrupt:
		// Corrupt images are per-request, so do not suppress images on subsequent calls.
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

// imageless strips media or images from messages when suppressed by recovery state.
func (r *run) imageless(route provider.Route, messages []*sessionsv1.Message) []*sessionsv1.Message {
	switch key := routeKey(route); {
	case r.recovery.noImages[key]:
		return contexts.WithoutMedia(messages)
	case r.recovery.corrupt[key]:
		return contexts.WithoutImages(messages)
	}
	return messages
}

// plainKey warns once per route if the saved API key contained non-ASCII characters that were stripped.
func (a *Agent) plainKey(r *run, instance provider.Instance, route provider.Route) {
	key := routeKey(route)
	if a.credentials == nil || r.recovery.keyed[key] {
		return
	}
	addKey(&r.recovery.keyed, key)
	// Inspect the unstripped saved credential since the route already removes non-ASCII characters.
	carried, ok := a.credentials.Credential(a.credentials.Carried(instance, route))
	if _, stripped := credentials.ASCIIKey(carried.APIKey); ok && stripped {
		a.tell(r, "⚠ The API key held characters that are not plain text, likely from a copy and paste, so they were left out. If the provider "+
			"still refuses it, copy the key again.")
	}
}

// vendorPrefix suggests a vendor-prefixed model ID on 404 errors when a matching catalog entry exists.
func (a *Agent) vendorPrefix(ctx context.Context, settings *config.Config, route provider.Route, failure *provider.APIError) string {
	if failure == nil || failure.StatusCode != 404 {
		return ""
	}
	model := strings.TrimSpace(route.Model)
	found := a.prefixed(ctx, settings, route, model)
	if found == "" {
		return ""
	}
	return fmt.Sprintf("%s is not a model ID %s recognizes (missing vendor prefix). Did you mean %s? Pick it with /model.", model,
		cmp.Or(a.providerTitle(settings, route.Provider), "the provider"), found)
}

// dropCarried removes rejected carrier blobs from stored assistant messages so future restarts do not resend them.
func (a *Agent) dropCarried(ctx context.Context, store sessions.Store, r *run, route provider.Route, digests []string) {
	key, drop, ok := a.transports.Drop(route, digests)
	if !ok || store == nil {
		return
	}
	id := r.sessionID()
	dropped, err := store.ShedCarriers(ctx, id, math.MaxInt64, key, drop)
	if err != nil {
		log.Warn().Str("session", id).Err(err).Msg("Failed to drop rejected carrier blobs from stored replies")
		return
	}
	if dropped > 0 {
		log.Info().Str("session", id).Str("carrier", key).Int("rows", dropped).Int("items", len(digests)).
			Msg("Dropped rejected carrier blobs from stored replies")
	}
}

// attemptFailed logs a failed provider call attempt with status, timing, and empty-response hints.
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

// failureHint returns a diagnostic hint for an empty response based on status code and latency.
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

// Thresholds for omitting oversized failed requests from conversation history.
const (
	oversizedMessages = 80
	oversizedTokens   = 50_000
	oversizedNotice   = "This message failed as too large for the model, so it was left out of the conversation. Run /compress or start a new " +
		"session with /new."
)

// oversized reports whether a terminal 400 error occurred on a request exceeding message or token thresholds.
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
