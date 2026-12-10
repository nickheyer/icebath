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

// Asks the model, retrying where that can help. A failure retries cannot fix, or that outlasts them, moves the session to the next model
// of its fallback chain and asks that one, after the rungs that change the request had their turn: the images the route refused, the
// output cap the account's credit covers, the reasoning the route takes. Guidance that came during a wait ends the call with errSteered
// when steerable. Gives the reply and the route that gave it
func (a *Agent) ask(ctx context.Context, r *run, settings *config.Config, instance provider.Instance, route provider.Route, steerable bool,
	build func(provider.Instance, provider.Route) *provider.Request) (*provider.Response, provider.Route, error) {
	// An eager failover no fallback took asks the same route again, its tries going on from those the eager call spent
	resume := 0
	// A fork's calls, such as an extension's background run over the session, count apart from the session's own under the fork's tag, as
	// a helper's do, and leave the session's prompt cache clock to the session's own replies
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
		// A correction of the person stopped the call or crossed its answer. An answer that crossed one is discarded, but it was spent
		// all the same, so it is counted as any answer is before the step is taken again with the correction
		redirected := errors.Is(err, errRedirected)
		if err == nil || redirected && response != nil {
			// The reply folds into the session's prompt cache clock before its usage is counted, which takes the event it leaves
			if fork == "" {
				a.cacheReply(r, route, request, response)
			}
			a.countReply(r, route, fork, response, time.Since(started))
			// A wire that tells no answer as it opens still has its headers read once the call ends
			if !a.heard(r) {
				a.capture(r, route, response.Header)
			}
			r.mu.Lock()
			r.asked, r.served = route.Model, response.Model
			r.mu.Unlock()
			// A faster tier the provider refused for the model on the account is left out of the session's requests for a while
			a.served(r, route, request, response)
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
		// The rungs that change the request run first: its images, the output cap the account's credit covers, the reasoning the route takes
		if a.imageRefusal(r, route, err, request.Messages) || a.afford(r, err) {
			continue
		}
		if a.refuseReasoning(r, settings, route, err) {
			// The request asked again carries the effort the route takes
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
			// A safety filter judges the whole conversation the same way each time, so its refusal moves the session to its next fallback
			// model at once
			reason = safetyReason
		}
		if reason == "" {
			a.prefixHint(ctx, r, settings, route, failure, err)
			return nil, route, err
		}
		// A fallback model is announced only while the chain has one not tried yet
		if a.fallbackLeft(r, settings) {
			if isEager {
				a.tell(r, eagerWords(failure, failure != nil && failure.Reason == provider.ReasonUpstreamRateLimit))
			} else {
				a.tell(r, cmp.Or(failureLabel(err, exhausted), "The provider failed")+". Trying a fallback model.")
			}
		}
		// What made the session switch, with the provider's words and the route's key masked, is what the line of the fallback model names
		r.noteTrigger(failure, route.APIKey)
		if !a.failover(ctx, r, settings, route, err, reason) {
			if isEager {
				resume = max(triesOf(early.err), 1)
				continue
			}
			// A connection that never opened left its rebuild to the fallback chain, which took nothing, so the rebuild runs now
			again, werr := a.rebuild(ctx, r, settings, instance, route, err, triesOf(err), true, steerable)
			if werr != nil {
				return nil, route, werr
			}
			if again {
				continue
			}
			a.prefixHint(ctx, r, settings, route, failure, err)
			// A switch for billing quotes the provider after its reason, so the reason is the start of it
			if strings.HasPrefix(reason, billingReason) {
				// The words of the account's billing stand in place of the refusal's, which say the same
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
		// The call starts again on the fallback model only so often since the model last answered, then the turn ends with the failure
		if th := turningOf(ctx); th != nil && !th.restarts.again(settings.GetInt(agentconfig.APIMaxRetries)) {
			th.exit = agentfailure.ExitRebuilt
			log.Warn().Str("session", r.sessionID()).Int("limit", settings.GetInt(agentconfig.APIMaxRetries)).
				Msg("The turn started its call again on a fallback model more times than its retries allow, so it ends")
			return nil, route, err
		}
		instance, route, err = a.step(ctx, r)
		// A main route that can't be had before any request goes out moves the session onto its fallback chain
		if err != nil && a.unroutable(ctx, r, settings, err) {
			instance, route, err = a.step(ctx, r)
		}
		if err != nil {
			return nil, route, err
		}
		a.recordRoute(ctx, r, settings, instance, route)
	}
}

// What the turn says before it falls back: that retries ran out, or what refused the request
func failureLabel(err error, exhausted bool) string {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
		return ""
	case exhausted:
		return "The provider still failed after every retry"
	case failure.StatusCode > 0:
		return fmt.Sprintf("The provider refused the request with HTTP status %d", failure.StatusCode)
	}
	return "The provider refused the request"
}

// Streams one reply, retried after a failure retrying can fix while nothing of it streamed, a stream that broke after part of the reply came
// given back cut at its length so the turn goes on from it. Whether the failure outlasted every retry. The request hooks hear each attempt,
// the stream observers each piece, and the plugins that classify failures each failure. A provider whose failure its retries rarely mend
// in time hands the session to its fallback at once unless it goes on from the tries of such a hand-over (resume), and guidance during a
// wait ends it with errSteered when steerable
func (a *Agent) complete(ctx context.Context, r *run, client provider.Client, instance provider.Instance, request *provider.Request,
	steerable bool, resume int) (*provider.Response, bool, error) {
	// The request counts as progress of the turn for as long as it runs, retries and their waits too, as upstream's heartbeat of a
	// request in flight does, so the liveness watchdog never stops a turn whose model is still answering. A request whose turn was stopped
	// counts no more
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
	// When the request began, before its first attempt, which a stop during it reports as the time it waited
	requested := time.Now()
	for attempt := resume; ; attempt++ {
		streamed, shown := false, false
		var partial partialStream
		started := time.Now()
		var first *time.Time
		told := a.preRequest(ctx, r, settings, th, route, request, attempt, started)
		if observed {
			a.hooks.Stream(ctx, settings, hooks.Started{Stream: base})
		}
		th.calling = true
		// This attempt alone writes the reply from here: a superseded attempt's late pieces are dropped, and the hold starts anew
		writer := r.claim()
		// Memory context the model repeated is kept off the windows, one scrubber for each response
		scrubber := memory.NewScrubber()
		// The step's own request runs under a context of its own, which a correction of the person stops alone (redirect.go)
		call, cancel := context.WithCancel(ctx)
		if steerable {
			r.mu.Lock()
			r.request = cancel
			r.mu.Unlock()
		}
		// What runs inside the call, such as what stands on the wire, reads the request it is of from the turn on its context
		response, err := client.Stream(th.bind(call), request, func(event provider.StreamEvent) error {
			if !r.current(writer) {
				return nil
			}
			// Only part of the reply counts as streamed: a line about the request leaves it free to be sent again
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
				// Text that may open a compaction frame the model echoed waits in the hold until the reply is classified (settleHold). The
				// leading line breaks of a response that showed nothing yet are not shown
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
				r.delta("", event.Text)
				if reasoning {
					a.hooks.Stream(ctx, settings, hooks.Delta{Stream: base, Text: event.Text, Kind: "reasoning"})
				}
			// A line of the wire or of an extension's provider can quote what the provider said, such as an address with a key in it, so its
			// secrets are masked before the session shows it, and the notice keeps it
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
				// What streamed before a step the provider stored is part of that step, so a break after it keeps none of it as the reply
				if event.Kind == provider.EventStep {
					partial.text.Reset()
					partial.tools = nil
				}
				folder := ""
				if request.Session != nil {
					folder = request.Session.Folder
				}
				// A step the provider ran is told as what the turn says before its tool calls once the store kept it, which a held turn keeps
				// for the model alone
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
		// Only the first attempt the user's turn sends is theirs: a retry of it goes as the route's default (upstream
		// _apply_user_turn_request_headers)
		request.UserTurn = false
		// The attempt is over, so a piece its wire tells late is dropped rather than written into what comes after it
		r.writer.CompareAndSwap(writer, writer+1)
		// A correction stopped the attempt, or came as its answer did: the step is taken again with it, the answer discarded, and what
		// showed of it stays shown until the step keeps it (redirected)
		crossed := steerable && ctx.Err() == nil && r.redirecting()
		// An attempt no wire sent, such as one a request middleware refused or answered, is told to the request hooks before how it ended
		told()
		// A stop that cut the request short is one during it
		th.calling = err != nil && ctx.Err() != nil
		if th.calling {
			// What streamed of the reply is kept as an interrupted reply, so the next turn has a record of it
			if store, serr := a.store(); serr == nil {
				th.final = a.keepPartial(ctx, store, r, settings, requested)
			}
		} else if !crossed {
			// What the scrubber still held back at the response's end goes the way of the rest of its text. A discarded answer shows no more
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
		// A stop or a correction that cut the attempt short is no failure of the provider, so the api_request_error hooks never hear of it
		// (upstream handle_api_interrupt)
		if crossed {
			return nil, false, errRedirected
		}
		if th.calling {
			return nil, false, err
		}
		a.requestFailed(ctx, settings, th, route, request, err, attempt, started)
		failure, ok := errors.AsType[*provider.APIError](err)
		if streamed && ctx.Err() == nil {
			// What came of the reply stays, and the turn asks the model to go on from it
			if cut := a.salvage(r, settings, failure, &partial, err); cut != nil {
				return cut, false, nil
			}
			return nil, false, a.refused(ctx, settings, instance, route, request, err)
		}
		// A limit that wraps a refusal of the reply's length is mended by the output cap alone, which the turn's overflow recovery clamps
		if ok && wrapped(failure) {
			failure.Retry = new(false)
		}
		// A refusal a rung of the turn changes the request for goes back to it at once, never sent again as it was, and a stop sends nothing
		// again
		retried := ok && failure.Retryable() && !reshapes(err) && ctx.Err() == nil
		a.attemptFailed(r, route, request, failure, attempt, retries, retried, time.Since(started))
		if ctx.Err() != nil {
			return nil, false, err
		}
		// What the run does while it recovers, as its status and the heartbeat of a subagent name it
		r.touch(fmt.Sprintf("recovering from a failed model call, attempt %d of %d", attempt+1, max(retries, attempt+1)))
		if !retried {
			return nil, false, a.refused(ctx, settings, instance, route, request, err)
		}
		facts := a.facts(ctx, settings, route)
		// A kind with a schedule of its own for this refusal, such as an overload it reports, waits as it says
		retry := instance.Spec.Retry(route, facts, failure, attempt+1, retryWait(failure, attempt), retries)
		// When a rate limit or a quota lifts, as the provider gave it in its reply or in its words. Zero when it said nothing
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
			// A model that reasons, by its facts or by the effort the request asked, is one whose thinking a proxy may cut off
			effort := request.Reasoning.Effort
			reasons := facts.Reasoning.Known && facts.Reasoning.Takes || effort != "" && effort != "none"
			return nil, true, &exhausted{failure: failure, label: a.providerTitle(settings, route.Provider), tries: tries, resets: resets,
				alone: len(a.chain(settings)) == 0, thinking: reasons, model: request.Model, provider: route.Provider}
		}
		// A provider that limits, fails or answers empty in a way its retries rarely mend in time hands the session to its fallback at once
		if resume == 0 {
			if reason := a.eager(r, settings, instance, failure, attempt); reason != "" {
				_, _, gaveUp := giveUp(attempt + 1)
				return nil, true, &eagerly{err: gaveUp, reason: reason}
			}
		}
		// A limit that lifts long after every retry could wait fails at once, so a fallback takes over or the user hears when it lifts
		if reset > 2*retryAfterCap {
			return giveUp(attempt + 1)
		}
		if attempt >= retry.Retries {
			// A failure of the network has the route's pooled connections dropped once in the call, and its tries start over on new ones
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
		// An empty reply the provider named no wait for waits longer with each try, as a provider that answers empty is often limiting
		if failure.Kind == provider.ErrEmptyResponse && failure.RetryAfter <= 0 && !retry.Own {
			retry.Wait = emptyWait(attempt)
		}
		// A limit whose lift the provider stated in its words, later than the wait, is named in the line shown while the call waits
		if failure.Kind == provider.ErrRateLimit && reset > retry.Wait && failure.RetryAfter <= 0 && !retry.Own {
			retry.Reason = "The provider is limiting requests. Its limit lifts in " + strs.Span(reset.Truncate(time.Minute)+time.Minute) + "."
		}
		log.Warn().Msgf("Retrying API call in %ss (attempt %d/%d) provider=%s model=%s policy=%s error=%s",
			strconv.FormatFloat(retry.Wait.Seconds(), 'f', -1, 64), attempt+1, retry.Retries, route.Provider, request.Model, retry.Policy,
			err)
		// The wait shows in place of the request's line while it lasts
		if err := a.backoff(ctx, r, retry.Wait, retry.Line(attempt+1), steerable); err != nil {
			return nil, false, err
		}
	}
}

// Longest wait a provider's Retry-After is followed for
const retryAfterCap = 600 * time.Second

// Wait before the next try of a failed request: what the provider asked, within the cap, otherwise two seconds doubling with each try up to
// a minute, with up to half of it again at random so retries of many sessions spread out
func retryWait(failure *provider.APIError, attempt int) time.Duration {
	if failure.RetryAfter > 0 {
		return min(failure.RetryAfter, retryAfterCap)
	}
	delay := min(2*time.Second<<min(attempt, 10), time.Minute)
	return delay + time.Duration(rand.Float64()*0.5*float64(delay))
}

// Tells the api_request_error hooks of a reply the provider's safety filter refused though the request succeeded, as they hear the same
// refusal sent as a failure, and logs it with the words the refusal came with
func (a *Agent) declined(ctx context.Context, settings *config.Config, th *turning, route provider.Route, request *provider.Request,
	response *provider.Response, attempt int, started time.Time) {
	said := cmp.Or(strings.TrimSpace(response.Message.GetText()), strings.TrimSpace(response.Message.GetReasoning()),
		strings.TrimSpace(response.Declined))
	log.Warn().Str("provider", route.Provider).Str("model", cmp.Or(response.Model, request.Model)).
		Msgf("Model declined to respond (finish_reason=content_filter): %s", cmp.Or(strs.Head(said, 500), "(no text)"))
	a.requestFailed(ctx, settings, th, route, request, &provider.APIError{Provider: route.Provider, Model: request.Model,
		Kind: provider.ErrContentFilter, Reason: provider.ReasonContentPolicy,
		Message: cmp.Or(said, "The provider's safety filter refused the reply.")}, attempt, started)
}

// A request the provider refused in a way no retry gets past, in the user's words: what refused it and what to do, then what the provider
// said. It unwraps to the provider's failure, so every rung of the turn and every reader of the failure still finds it
type refusedCall struct {
	failure *provider.APIError
	// The provider's label and the model the request asked for
	label, model string
	// How the route's credential is fixed when the provider refuses it: oauth for a sign-in, api_key for a key
	auth string
	// The listed id with the vendor prefix a model the provider does not have most likely lost, empty for none
	suggestion string
}

func (e *refusedCall) Unwrap() error { return e.failure }

func (e *refusedCall) Error() string {
	return agentfailure.Refused(e.failure, e.label, e.model, e.auth, e.suggestion)
}

// refused gives a failure the call ends on without retrying it as the provider's refusal in the user's words, and the failure as it is when
// it is no provider's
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
	}
	return &refusedCall{failure: failure, label: a.providerTitle(settings, route.Provider), model: model, auth: a.authOf(instance, route),
		suggestion: suggestion}
}

// authOf names how the route's credential is fixed when the provider refuses it: oauth for a sign-in, another program's included, and
// api_key for a key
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
	// An account of a kind that signs in, which holds no key of its own, is a sign-in
	if kind == provider.AuthOAuth || kind == provider.AuthGCPOAuth || kind == "" && instance.ID != "" && instance.Spec.SignIn && !instance.Spec.Keyed() {
		return string(provider.AuthOAuth)
	}
	return string(provider.AuthAPIKey)
}

// prefixed is the listed id a bare model id the provider refused most likely lost its vendor prefix from: the one id of the route's
// listing this computer keeps that is a vendor, a slash and the model, while no listed id is the model itself. Empty when there is none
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

// prefixHint tells which listed id a bare model id the provider refused with 404 most likely lost its vendor prefix from, unless the refusal
// the call ends on names that id already
func (a *Agent) prefixHint(ctx context.Context, r *run, settings *config.Config, route provider.Route, failure *provider.APIError, err error) {
	if refused, ok := errors.AsType[*refusedCall](err); ok && refused.suggestion != "" {
		return
	}
	if hint := a.vendorPrefix(ctx, settings, route, failure); hint != "" {
		a.tell(r, "⚠ "+hint)
	}
}

// mendable reports a refusal a rung of the turn still takes once the call gives it back, so the turn does not end on it there: a session or
// request too large for the model or the account's tier, an image too large before its images were shrunk, a reply longer than the model
// allows, the provider's own summarizing refused, and images in tool results refused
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

// withoutRefused builds each request as build does, without the images or media its route refused (upstream
// strip_images_for_rejecting_model). The request a side question asks over was kept as it was built, so a copy takes its place there rather
// than the kept request being changed while a side question may read it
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

// The attempt of a model call that went out last, kept for the dump of the failure the call ends on
type lastAttempt struct {
	mu sync.Mutex
	// Request built last and the route it was built for
	request *provider.Request
	route   provider.Route
	// What of the request went out last through an exchange, nil while nothing did
	sent *provider.Sent
}

// keeping builds each request as build does, and records every attempt of it as it goes out, after what the request's own Sending hears
func (l *lastAttempt) keeping(build func(provider.Instance, provider.Route) *provider.Request) func(provider.Instance, provider.Route) *provider.Request {
	return func(instance provider.Instance, route provider.Route) *provider.Request {
		request := build(instance, route)
		sending := request.Sending
		l.mu.Lock()
		l.request, l.route, l.sent = request, route, nil
		l.mu.Unlock()
		request.Sending = func(sent provider.Sent) {
			l.mu.Lock()
			// A late attempt of a request built before is not this one's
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

// attempt gives the route and the attempt the call went out with last: what went out through an exchange, otherwise the request as the
// hooks view it, for a wire that sends nothing through one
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

// dumpFailure writes the request a call ended on to the logs of the session's profile, whatever the dump setting says: when every retry,
// fallback model and wait ran out, and when the provider refused it in a way nothing gets past and no rung of the turn takes the refusal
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
	// The dump names the provider's failure as the provider gave it, not the words the user is told
	cause := err
	if failure, ok := errors.AsType[*provider.APIError](err); ok {
		cause = failure
	}
	route, sent := last.attempt(settings)
	a.dumpRequest(r, route, sent, reason, cause)
}
