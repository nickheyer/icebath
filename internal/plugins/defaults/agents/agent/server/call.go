package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/memory"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ask calls the model with retries, request-shaping adjustments (image removal, output cap, reasoning effort), and model fallback.
// Returns the response and route used, or errSteered if interrupted by steering.
func (a *Agent) ask(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route, steerable bool,
	build func(provider.Instance, provider.Route) *provider.Request) (*provider.Response, provider.Route, error) {
	// Remaining retry budget when an eager failover is not taken by the fallback chain.
	resume := 0
	// Forked calls (such as background extension runs) track usage under the fork tag and do not update the session cache clock.
	fork := forkOf(ctx)
	for {
		client, err := a.transports.Client(route)
		if err != nil {
			return nil, route, err
		}
		a.plainKey(r, instance, route)
		started := time.Now()
		request := build(instance, route)
		a.unheard(r)
		response, exhausted, err := a.complete(ctx, r, client, instance, request, steerable, resume)
		resume = 0
		// Count token usage even for responses discarded due to a user redirect.
		redirected := errors.Is(err, errRedirected)
		if err == nil || redirected && response != nil {
			// The reply is folded into the cache clock before counting usage so the event is recorded.
			if fork == "" {
				a.cacheReply(r, route, request, response)
			}
			a.countReply(r, route, fork, response, time.Since(started))
			// Read response headers at completion if the stream did not emit an opened event.
			if !a.heard(r) {
				a.capture(r, route, response.Header)
			}
			r.mu.Lock()
			r.asked, r.served = route.Model, response.Model
			r.mu.Unlock()
			// Record account/tier refusals to temporarily exclude that tier from future requests.
			a.served(r, route, request, response)
			// The provider served the model, so a recorded "no such model" refusal no longer applies.
			a.models.Host().ForgetGone(settings, route)
		}
		if redirected {
			return nil, route, err
		}
		if err == nil {
			return response, route, nil
		}
		if ctx.Err() != nil || errors.Is(err, errSteered) {
			return nil, route, err
		}
		failure, _ := errors.AsType[*provider.APIError](err)
		// Try request-level adjustments before falling back to another model.
		if a.imageRefusal(r, route, err, request.Messages) || a.afford(r, err) {
			continue
		}
		if a.refuseReasoning(r, settings, route, err) {
			// The downgraded reasoning effort is persisted so subsequent retries use it.
			a.recordRoute(ctx, r, settings, instance, route)
			continue
		}
		early, isEager := errors.AsType[*eagerly](err)
		var reason string
		switch {
		case isEager:
			reason = early.reason
		case a.spent(r, route, failure):
			reason = refusedAgain
		default:
			reason = fallbackReason(err, exhausted)
		}
		if reason == "" && safetyFallback(err) {
			// Safety filters reject the same conversation deterministically, so move straight to fallback.
			reason = safetyReason
		}
		if reason == "" {
			a.prefixHint(ctx, r, settings, route, failure, err)
			return nil, route, err
		}
		// The switch is announced only while untried fallback models remain in the chain.
		if a.fallbackLeft(r, settings) {
			if isEager {
				a.tell(r, eagerWords(failure, failure != nil && failure.Reason == provider.ReasonUpstreamRateLimit))
			} else {
				a.tell(r, cmp.Or(failureLabel(err, exhausted), "Provider failed")+". Trying a fallback model.")
			}
		}
		// This records the masked failure reason for the fallback model log.
		r.noteTrigger(failure, route.APIKey)
		if !a.failover(ctx, r, settings, route, err, reason) {
			if isEager {
				resume = max(triesOf(early.err), 1)
				continue
			}
			// Retry connection rebuild if no fallback model accepted the handoff.
			again, werr := a.rebuild(ctx, r, settings, instance, route, err, triesOf(err), true, steerable)
			if werr != nil {
				return nil, route, werr
			}
			if again {
				continue
			}
			a.prefixHint(ctx, r, settings, route, failure, err)
			// Billing fallbacks preserve the billing prefix in the error message.
			if strings.HasPrefix(reason, billingReason) {
				// If wrapped in refusedCall, unwrap the underlying APIError so billing wraps the raw provider error.
				if refused, ok := errors.AsType[*refusedCall](err); ok {
					err = refused.failure
				}
				return nil, route, a.billing(route, err)
			}
			return nil, route, err
		}
		if reason == safetyReason {
			r.recovery.refiled = true
		}
		r.restart()
		// Cap fallback model restarts per turn using api_max_retries.
		if th := turningOf(ctx); th != nil && !th.restarts.again(settings.GetInt(agentconfig.APIMaxRetries)) {
			th.exit = agentfailure.ExitRebuilt
			log.Warn().Str("session", r.sessionID()).Int("limit", settings.GetInt(agentconfig.APIMaxRetries)).
				Msg("Turn exceeded fallback restart limit, ending turn")
			return nil, route, err
		}
		instance, route, err = a.step(ctx, r)
		// Move onto the fallback chain if the primary route cannot be resolved.
		if err != nil && a.unroutable(ctx, r, settings, err) {
			instance, route, err = a.step(ctx, r)
		}
		if err != nil {
			return nil, route, err
		}
		a.recordRoute(ctx, r, settings, instance, route)
	}
}

// failureLabel returns a concise summary of why a request failed before falling back.
func failureLabel(err error, exhausted bool) string {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
		return ""
	case exhausted:
		return "Provider still failed after all retries"
	case failure.StatusCode > 0:
		return fmt.Sprintf("Provider rejected the request with HTTP status %d", failure.StatusCode)
	}
	return "Provider rejected the request"
}

// complete streams a single reply with retries for transient failures before any output streams, salvaging partial streams.
// Fires request/stream hooks and failure classifiers, triggers eager failover when configured (resuming at resume), and returns errSteered on steering.
func (a *Agent) complete(ctx context.Context, r *run, client provider.Client, instance provider.Instance, request *provider.Request,
	steerable bool, resume int) (*provider.Response, bool, error) {
	// This marks the turn as actively making progress for the duration of the call (including retry waits) so the liveness watchdog does not trip.
	running := r.progress.begin()
	defer running()
	defer context.AfterFunc(ctx, running)()
	settings := a.settings(r)
	retries := settings.GetInt(agentconfig.APIMaxRetries)
	route := client.Route()
	th := turningOf(ctx)
	th.calls++
	th.request = fmt.Sprintf("%s:api:%d", th.ID, th.calls)
	th.uses = dataUse(th.uses, request.DataUse)
	r.mu.Lock()
	r.uses = dataUse(r.uses, request.DataUse)
	r.mu.Unlock()
	request.Classify = a.classifier(ctx, settings, route, request)
	observed := a.hooks.Has(settings, hooks.StreamStart) || a.hooks.Has(settings, hooks.StreamDelta) || a.hooks.Has(settings, hooks.StreamEnd)
	reasoning := a.hooks.StreamsReasoning(settings)
	base := th.stream(route, request.Model)
	// Record call start time before the first attempt for elapsed wait reporting.
	requested := time.Now()
	for attempt := resume; ; attempt++ {
		streamed, shown := false, false
		// True once the provider streamed any reasoning of this attempt.
		thought := false
		var partial partialStream
		started := time.Now()
		var first *time.Time
		told := a.preRequest(ctx, r, settings, th, route, request, attempt, started)
		if observed {
			a.hooks.Stream(ctx, settings, hooks.Started{Stream: base})
		}
		th.calling = true
		// Claiming the writer token ensures late events from superseded attempts are ignored and pending output buffers reset.
		writer := r.claim()
		// Scrub echoed memory context from streamed output.
		scrubber := memory.NewScrubber()
		// A child context lets user corrections cancel only this attempt (see redirect.go).
		call, cancel := context.WithCancel(ctx)
		if steerable {
			r.mu.Lock()
			r.request = cancel
			r.mu.Unlock()
		}
		// Bind turn metadata to the call context for transport-level inspection.
		response, err := client.Stream(th.bind(call), request, func(event provider.StreamEvent) error {
			if !r.current(writer) {
				return nil
			}
			// An attempt counts as streamed only after content deltas arrive, so status events do not prevent retries.
			streamed = streamed || event.Delivers()
			if event.Delivers() && first == nil {
				now := time.Now()
				first = &now
			}
			switch event.Kind {
			case provider.EventOpened:
				a.opened(r, route, event)
			case provider.EventTextDelta:
				partial.text.WriteString(event.Text)
				// Hold text that may start a compaction marker until classified (settleHold), and strip leading newlines before output appears.
				visible := r.hold.feed(ctx, base, scrubber.Feed(event.Text))
				if !shown {
					visible = strings.TrimLeft(visible, "\n")
				}
				if visible != "" {
					shown = true
					if !th.held {
						r.delta(visible, "")
					}
					if observed {
						a.hooks.Stream(ctx, settings, hooks.Delta{Stream: base, Text: visible, Kind: "text"})
					}
				}
			case provider.EventReasoningDelta:
				thought = thought || event.Text != ""
				r.delta("", event.Text)
				if reasoning {
					a.hooks.Stream(ctx, settings, hooks.Delta{Stream: base, Text: event.Text, Kind: "reasoning"})
				}
			// Redact secrets from transport or extension status text before showing it to the user.
			case provider.EventStatus:
				if text := strings.TrimSpace(event.Text); text != "" {
					a.tell(r, maskedFailure(settings.Profile(), text))
				}
			case provider.EventWait:
				r.waiting(maskedFailure(settings.Profile(), event.Text))
			case provider.EventActivity:
				r.touch(maskedFailure(settings.Profile(), event.Text))
			case provider.EventToolStart:
				if event.Text != "" {
					partial.tools = append(partial.tools, event.Text)
				}
			case provider.EventStep, provider.EventProgress:
				// Reset partial tracking after a provider-managed step commits.
				if event.Kind == provider.EventStep {
					partial.text.Reset()
					partial.tools = nil
				}
				folder := ""
				if request.Session != nil {
					folder = request.Session.Folder
				}
				// Emit interim commentary before tool calls once the step is stored.
				var note interimWords
				if event.Kind == provider.EventStep && event.Message != nil {
					note = heldInterim(r, settings, th, event.Message)
				}
				if err := a.stepped(r, event, folder); err != nil {
					return err
				}
				a.interim(ctx, settings, th, route, note)
			}
			return nil
		})
		if steerable {
			r.mu.Lock()
			r.request = nil
			r.mu.Unlock()
		}
		cancel()
		// Only the initial user-turn attempt includes the UserTurn header (upstream _apply_user_turn_request_headers).
		request.UserTurn = false
		// Advancing the writer token drops late callbacks from this attempt.
		r.writer.CompareAndSwap(writer, writer+1)
		// If a user correction arrived, discard this response and keep streamed output visible until the retry replaces it.
		crossed := steerable && ctx.Err() == nil && r.redirecting()
		// Flush pre/post request hooks for attempts rejected before transport.
		told()
		// Mark whether the call ended due to context cancellation.
		th.calling = err != nil && ctx.Err() != nil
		if th.calling {
			// Persist any streamed partial reply as interrupted so the next turn retains it.
			if store, serr := a.store(); serr == nil {
				th.final = a.keepPartial(ctx, store, r, settings, requested)
			}
		} else if !crossed {
			// Flush any remaining scrubbed text when the attempt was not redirected.
			tail := r.hold.feed(ctx, base, scrubber.Flush())
			if !shown {
				tail = strings.TrimLeft(tail, "\n")
			}
			if tail != "" {
				if !th.held {
					r.delta(tail, "")
				}
				if observed {
					a.hooks.Stream(ctx, settings, hooks.Delta{Stream: base, Text: tail, Kind: "text"})
				}
			}
		}
		if err == nil {
			// A provider that does not stream its reasoning returns it whole with the reply. Watchers get it as one block now,
			// before the tool calls or the answer it led to, instead of only with the stored message.
			if whole := response.Message.GetReasoning(); !thought && whole != "" && !crossed && !th.held {
				r.delta("", whole)
			}
			if observed {
				a.hooks.Stream(ctx, settings, hooks.Ended{Stream: base, Text: response.Message.GetText(), Finished: true})
			}
			a.postRequest(ctx, r, settings, th, route, request, response, started, first)
			if response.FinishReason == "content_filter" {
				a.declined(ctx, settings, th, route, request, response, attempt, started)
			}
			if crossed {
				return response, false, errRedirected
			}
			return response, false, nil
		}
		if observed {
			a.hooks.Stream(ctx, settings, hooks.Ended{Stream: base, Error: hooks.Optional(err.Error())})
		}
		// User interrupts and redirects are not provider errors, so skip api_request_error hooks (upstream handle_api_interrupt).
		if crossed {
			return nil, false, errRedirected
		}
		if th.calling {
			return nil, false, err
		}
		a.requestFailed(ctx, settings, th, route, request, err, attempt, started)
		failure, ok := errors.AsType[*provider.APIError](err)
		if streamed && ctx.Err() == nil {
			// Salvage partial streamed output and ask the model to continue.
			if cut := a.salvage(r, settings, failure, &partial, err); cut != nil {
				return cut, false, nil
			}
			return nil, false, a.refused(ctx, settings, instance, route, request, err)
		}
		// Disable retries for wrapped length errors so overflow recovery can clamp max_tokens.
		if ok && wrapped(failure) {
			failure.Retry = new(false)
		}
		// Do not retry errors handled by request-shaping rungs or canceled contexts.
		retried := ok && failure.Retryable() && !reshapes(err) && ctx.Err() == nil
		a.attemptFailed(r, route, request, failure, attempt, retries, retried, time.Since(started))
		if ctx.Err() != nil {
			return nil, false, err
		}
		// Update run status and subagent heartbeat while recovering.
		r.touch(fmt.Sprintf("recovering from a failed model call, attempt %d of %d", attempt+1, max(retries, attempt+1)))
		if !retried {
			return nil, false, a.refused(ctx, settings, instance, route, request, err)
		}
		facts := a.facts(ctx, settings, route)
		// Apply provider-specific retry schedules when available.
		retry := instance.Spec.Retry(route, facts, failure, attempt+1, retryWait(failure, attempt), retries)
		// Extract rate-limit or quota reset duration from the error, if provided.
		var reset time.Duration
		if failure.Kind == provider.ErrRateLimit || failure.Kind == provider.ErrQuota {
			reset = resetOf(failure)
		}
		var resets time.Time
		if reset > 0 {
			resets = time.Now().Add(reset)
		}
		giveUp := func(tries int) (*provider.Response, bool, error) {
			log.Error().Msgf("API call failed after %d retries. %s | provider=%s model=%s msgs=%d", attempt, err, route.Provider,
				request.Model, len(request.Messages))
			// Check if the model uses reasoning so callers can warn about proxy timeouts.
			effort := request.Reasoning.Effort
			reasons := facts.Reasoning.Known && facts.Reasoning.Takes || effort != "" && effort != "none"
			return nil, true, &exhausted{failure: failure, label: a.providerTitle(settings, route.Provider), tries: tries, resets: resets,
				alone: len(a.chain(settings)) == 0, thinking: reasons, model: request.Model, provider: route.Provider}
		}
		// Trigger eager failover when the provider exhibits a pattern unlikely to recover via retries.
		if resume == 0 {
			if reason := a.eager(r, settings, instance, failure, attempt); reason != "" {
				_, _, gaveUp := giveUp(attempt + 1)
				return nil, true, &eagerly{err: gaveUp, reason: reason}
			}
		}
		// Fail immediately if the rate-limit reset exceeds twice the retry-after cap.
		if reset > 2*retryAfterCap {
			return giveUp(attempt + 1)
		}
		if attempt >= retry.Retries {
			// Rebuild pooled connections once after exhausting retries on a network failure.
			again, werr := a.rebuild(ctx, r, settings, instance, route, err, attempt+1, false, steerable)
			if werr != nil {
				return nil, false, werr
			}
			if again {
				attempt = -1
				continue
			}
			return giveUp(attempt + 1)
		}
		// Back off longer on empty responses without Retry-After, as this often indicates rate limiting.
		if failure.Kind == provider.ErrEmptyResponse && failure.RetryAfter <= 0 && !retry.Own {
			retry.Wait = emptyWait(attempt)
		}
		// When the parsed rate-limit reset time exceeds the retry wait, show it in the wait status.
		if failure.Kind == provider.ErrRateLimit && reset > retry.Wait && failure.RetryAfter <= 0 && !retry.Own {
			retry.Reason = "The provider is rate-limiting requests. Limit resets in " + strs.Span(reset.Truncate(time.Minute)+time.Minute) + "."
		}
		log.Warn().Msgf("Retrying API call in %ss (attempt %d/%d) provider=%s model=%s policy=%s error=%s",
			strconv.FormatFloat(retry.Wait.Seconds(), 'f', -1, 64), attempt+1, retry.Retries, route.Provider, request.Model, retry.Policy,
			err)
		// This displays the wait status while backing off.
		if err := a.backoff(ctx, r, retry.Wait, retry.Line(attempt+1), steerable); err != nil {
			return nil, false, err
		}
	}
}

// retryAfterCap is the maximum honored Retry-After duration.
const retryAfterCap = 600 * time.Second

// retryWait returns the delay before the next retry, honoring Retry-After up to retryAfterCap or using exponential backoff with jitter.
func retryWait(failure *provider.APIError, attempt int) time.Duration {
	if failure.RetryAfter > 0 {
		return min(failure.RetryAfter, retryAfterCap)
	}
	delay := min(2*time.Second<<min(attempt, 10), time.Minute)
	return delay + time.Duration(rand.Float64()*0.5*float64(delay))
}

// declined logs and fires api_request_error hooks when a response stops with finish_reason=content_filter.
func (a *Agent) declined(ctx context.Context, settings *config.Config, th *turning, route provider.Route, request *provider.Request,
	response *provider.Response, attempt int, started time.Time) {
	said := cmp.Or(strings.TrimSpace(response.Message.GetText()), strings.TrimSpace(response.Message.GetReasoning()),
		strings.TrimSpace(response.Declined))
	log.Warn().Str("provider", route.Provider).Str("model", cmp.Or(response.Model, request.Model)).
		Msgf("Model declined to respond (finish_reason=content_filter): %s", cmp.Or(strs.Head(said, 500), "(no text)"))
	a.requestFailed(ctx, settings, th, route, request, &provider.APIError{Provider: route.Provider, Model: request.Model,
		Kind: provider.ErrContentFilter, Reason: provider.ReasonContentPolicy,
		Message: cmp.Or(said, "The provider's safety filter blocked the reply.")}, attempt, started)
}

// refusedCall wraps a non-retryable provider APIError with user-facing guidance while unwrapping to the original APIError.
type refusedCall struct {
	failure *provider.APIError
	// Provider display label and requested model.
	label, model string
	// Credential fix mode ("oauth" or "api_key") when rejected.
	auth string
	// Candidate catalog ID with vendor prefix if a bare model ID was not found.
	suggestion string
}

func (e *refusedCall) Unwrap() error { return e.failure }

func (e *refusedCall) Error() string {
	return agentfailure.Refused(e.failure, e.label, e.model, e.auth, e.suggestion)
}

// refused wraps a provider APIError in a user-facing refusedCall, returning non-provider errors unchanged.
func (a *Agent) refused(ctx context.Context, settings *config.Config, instance provider.Instance, route provider.Route,
	request *provider.Request, err error) error {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return err
	}
	model := cmp.Or(request.Model, route.Model)
	suggestion := ""
	if agentfailure.ReasonOf(failure) == provider.ReasonModelNotFound {
		suggestion = a.prefixed(ctx, settings, route, model)
		// Remember the refusal so diagnostics and the Retired report explain the model is no longer served.
		gone := route
		gone.Model = cmp.Or(route.Model, model)
		a.models.Host().LearnGone(settings, gone, failure.Message)
	}
	return &refusedCall{failure: failure, label: a.providerTitle(settings, route.Provider), model: model, auth: a.authOf(instance, route),
		suggestion: suggestion}
}

// authOf determines the credential type ("oauth" or "api_key") for error guidance.
func (a *Agent) authOf(instance provider.Instance, route provider.Route) string {
	kind := route.Auth
	if a.credentials != nil {
		if credential, ok := a.credentials.Credential(a.credentials.Carried(instance, route)); ok {
			if credential.Origin == credentials.External {
				return string(provider.AuthOAuth)
			}
			kind = cmp.Or(credential.Auth, kind)
		}
	}
	// Treat sign-in-only accounts without an API key as OAuth.
	if kind == provider.AuthOAuth || kind == provider.AuthGCPOAuth || kind == "" && instance.ID != "" && instance.Spec.SignIn && !instance.Spec.Keyed() {
		return string(provider.AuthOAuth)
	}
	return string(provider.AuthAPIKey)
}

// prefixed returns a unique vendor-prefixed model ID from the local catalog when a bare model ID is missing.
func (a *Agent) prefixed(ctx context.Context, settings *config.Config, route provider.Route, model string) string {
	model = strings.TrimSpace(model)
	host := a.models.Host()
	if host == nil || model == "" || strings.Contains(model, "/") {
		return ""
	}
	rows, ok := host.Listing(models.Offline(ctx), settings, route, false)
	if !ok {
		return ""
	}
	found := ""
	for _, row := range rows {
		id := strings.TrimSpace(row.ID)
		if strings.EqualFold(id, model) {
			return ""
		}
		vendor, bare, cut := strings.Cut(id, "/")
		if !cut || strings.TrimSpace(vendor) == "" || !strings.EqualFold(strings.TrimSpace(bare), model) {
			continue
		}
		if found != "" && found != id {
			return ""
		}
		found = id
	}
	return found
}

// prefixHint notifies the session with a vendor-prefix hint on 404 unless refusedCall already includes one.
func (a *Agent) prefixHint(ctx context.Context, r *run, settings *config.Config, route provider.Route, failure *provider.APIError, err error) {
	if refused, ok := errors.AsType[*refusedCall](err); ok && refused.suggestion != "" {
		return
	}
	if hint := a.vendorPrefix(ctx, settings, route, failure); hint != "" {
		a.tell(r, "⚠ "+hint)
	}
}

// mendable reports whether the turn's recovery rungs can handle err (context overflow, oversized image, output cap, native compaction refusal, or tool image rejection).
func (r *run) mendable(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false
	}
	if failure.Compressible() || wrapped(failure) {
		return true
	}
	r.mu.Lock()
	shrunk, native, stripped := r.cx.shrink > 0, r.cx.nativeOff, r.cx.stripTools
	r.mu.Unlock()
	refusal := contexts.Refused(failure, contexts.Load{})
	return pressure(refusal) || refusal == contexts.ImageTooLarge && !shrunk || nativeRejected(err) && !native || toolImagesRefused(err) && !stripped
}

// withoutRefused wraps build to strip media rejected by the route (upstream strip_images_for_rejecting_model),
// copying the request if r.sent already points to it so concurrent side questions see an immutable snapshot.
func (r *run) withoutRefused(build func(provider.Instance, provider.Route) *provider.Request) func(provider.Instance, provider.Route) *provider.Request {
	return func(instance provider.Instance, route provider.Route) *provider.Request {
		request := build(instance, route)
		messages := r.imageless(route, request.Messages)
		if slices.Equal(messages, request.Messages) {
			return request
		}
		stripped := *request
		stripped.Messages = messages
		r.mu.Lock()
		if r.sent != nil && r.sent.request == request {
			r.sent = &sentRequest{request: &stripped, route: route}
		}
		r.mu.Unlock()
		return &stripped
	}
}

// lastAttempt tracks the most recent model call request, route, and transmitted payload for failure dumps.
type lastAttempt struct {
	mu sync.Mutex
	// Most recently built request and its route.
	request *provider.Request
	route   provider.Route
	// Transmitted payload from the exchange, or nil if not sent.
	sent *provider.Sent
}

// keeping wraps build to record each built request and its last transmitted payload.
func (l *lastAttempt) keeping(build func(provider.Instance, provider.Route) *provider.Request) func(provider.Instance, provider.Route) *provider.Request {
	return func(instance provider.Instance, route provider.Route) *provider.Request {
		request := build(instance, route)
		sending := request.Sending
		l.mu.Lock()
		l.request, l.route, l.sent = request, route, nil
		l.mu.Unlock()
		request.Sending = func(sent provider.Sent) {
			l.mu.Lock()
			// Ignore late callbacks from an earlier request.
			if l.request == request {
				l.sent = &sent
			}
			l.mu.Unlock()
			if sending != nil {
				sending(sent)
			}
		}
		return request
	}
}

// attempt returns the route and last sent payload, synthesizing a hook view if the transport did not record one.
func (l *lastAttempt) attempt(settings *config.Config) (provider.Route, provider.Sent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sent != nil {
		return l.route, *l.sent
	}
	sent := provider.Sent{Route: l.route, Mode: l.route.Mode, At: time.Now()}
	if l.request != nil {
		if body, err := json.Marshal(hooks.RequestView(settings, l.request)); err == nil {
			sent.Body = body
		}
	}
	return l.route, sent
}

// dumpFailure logs the final request when retries are exhausted or a non-mendable client error occurs.
func (a *Agent) dumpFailure(r *run, settings *config.Config, last *lastAttempt, err error) {
	reason := ""
	if _, ok := errors.AsType[*exhausted](err); ok {
		reason = "max_retries_exhausted"
	} else if _, ok := errors.AsType[*refusedCall](err); ok && !r.mendable(err) {
		reason = "non_retryable_client_error"
	}
	if reason == "" {
		return
	}
	// Logging the raw APIError avoids the formatted refusedCall message.
	cause := err
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		cause = failure
	}
	route, sent := last.attempt(settings)
	a.dumpRequest(r, route, sent, reason, cause)
}
