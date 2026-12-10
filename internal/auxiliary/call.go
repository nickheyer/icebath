package auxiliary

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The fallback reasons explain why a failed call moves to the next route
const (
	reasonAuth    = "auth error"
	reasonPayment = "payment error"
	// reasonBilling is a provider whose every account is out of credit before the call goes out. The call moves on like a rate limit, and
	// the route is never skipped for the quarantine, as the accounts' status keeps the refusal until credit returns
	reasonBilling    = "out of credit"
	reasonRateLimit  = "rate limit"
	reasonModel      = "model incompatible with route"
	reasonMissing    = "model not found"
	reasonInvalid    = "invalid provider response"
	reasonOverloaded = "provider overloaded"
	reasonServer     = "server error"
	reasonTimeout    = "request timed out"
	reasonConnection = "connection error"
	reasonLongTier   = "long context tier"
	// reasonStructured is a refusal with no HTTP status that still came with an error body of its own
	reasonStructured = "structured provider error"
)

// The fallback reason of each failure reason that another route may cure, whatever else the failure says
var labels = map[provider.Reason]string{
	provider.ReasonAuth: reasonAuth, provider.ReasonAuthPermanent: reasonAuth, provider.ReasonBilling: reasonPayment,
	provider.ReasonRateLimit: reasonRateLimit, provider.ReasonUpstreamRateLimit: reasonRateLimit, provider.ReasonModelNotFound: reasonMissing,
	provider.ReasonEntitlement: reasonModel, provider.ReasonIncomplete: reasonInvalid, provider.ReasonOverloaded: reasonOverloaded,
	provider.ReasonServerError: reasonServer, provider.ReasonLongContextTier: reasonLongTier,
}

// Reasons of a refusal of the request's own shape. Another provider gets the same request, so it helps only once a parameter rung changed
// the request
var shapes = []provider.Reason{provider.ReasonFormat, provider.ReasonRoleAlternation, provider.ReasonToolMedia,
	provider.ReasonReasoningMandatory, provider.ReasonGrammar, provider.ReasonImageTooLarge, provider.ReasonImageCorrupt,
	provider.ReasonEncrypted, provider.ReasonThinkingSignature, provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge,
	provider.ReasonLongContextBeta}

// shim is the reply that a router sends in place of a completion when its upstream timed out
const shim = "Connect timeout, please try again later."

// reasoningFields lists the request fields that carry reasoning. The call drops them all when a route refuses them
var reasoningFields = []string{"reasoning", "reasoning_effort", "thinking", "thinking_config", "thinkingconfig", "thinking_budget", "thinkingbudget",
	"enable_thinking", "think", "verbosity"}

// Words of a refused reply format: a grammar server that could not compile the schema, and the format fields of a native Gemini request
var (
	grammarWords = []string{"guided_grammar", "xgrammar", "compile_grammar_error"}
	schemaFields = []string{"response mime type", "response_schema", "response_json_schema"}
)

// Words of a refused reply format that speak of what the route's model can do rather than of the schema sent
var capabilityWords = []string{"unavailable", "does not support", "doesn't support", "not supported", "unsupported parameter",
	"unsupported_parameter", "unknown parameter", "unrecognized request argument", "unrecognized parameter", "extra inputs are not permitted"}

// Words of a refused reasoning value, beside a level outside the set the route takes, such as an effort the model does not have
var valueWords = []string{"invalid_reasoning_effort", "unsupported value", "invalid value"}

var afford = regexp.MustCompile(`(?i)can only afford\s+[0-9]`)

// timeout is the error for a call that ran out of time. full reports whether the call never sent any output
type timeout struct {
	text string
	full bool
}

func (t *timeout) Error() string { return t.text }

// Timeout reports true, so the failures that wait for a later retry count a call stopped for silence among the timeouts
func (t *timeout) Timeout() bool { return true }

// noTools is the error for a call that offers tools on a route where the model has no tool support. Another route may still answer the
// call, so the call falls back
type noTools struct{ text string }

func (e *noTools) Error() string { return e.text }

// toolless returns the refusal for a call that offers tools on the route, where the model has no tool support. The refusal uses the
// provider label that the user knows
func (c *Client) toolless(route provider.Route) error {
	label := route.Provider
	if instance, ok := c.Providers.Instance(c.Config, route.Provider); ok {
		label = instance.Label()
	}
	return &noTools{text: fmt.Sprintf("%s on %s can't call tools, but this call offers the model tools. Pick a model that calls tools "+
		"for the job under Helper models in /settings.", route.Model, label)}
}

// refusesTools reports whether the lessons from the provider refusals say that the route model has no tool support. A client without a
// host has no lessons
func (c *Client) refusesTools(route provider.Route) bool {
	catalog := c.Tasks.catalog()
	return catalog != nil && catalog.Learned(c.Config, route).Tools == provider.No
}

// attempt returns the answer from one route, and whether a parameter rung changed the request before the call failed. It retries on the
// route while a retry can help: after a brief network error, once at a rate limit, and once without each request part that the route
// refuses. A call that offers tools never goes to a model without tool support, and the transport never sends that call without its tools
func (c *Client) attempt(ctx context.Context, task Task, s settings, next candidate, request Request) (Answer, bool, error) {
	if next.refused != nil {
		return Answer{}, false, next.refused
	}
	// A route of the session's main provider goes out with the credential the session holds now, never one kept from before a rotation
	next.route = c.live(next.route)
	client, err := c.Transports.Client(next.route)
	if err != nil {
		return Answer{}, false, err
	}
	spec, _ := c.Providers.RouteSpec(next.route)
	model := next.route.Model
	// The facts include the lessons that earlier calls learned from the provider refusals
	facts := c.facts(ctx, next.route)
	if len(request.Tools) > 0 && facts.Tools == provider.No {
		return Answer{}, false, c.toolless(next.route)
	}
	// A transport that learns during the call that the model has no tool support sends the call again without the tools, so the call
	// compares the lesson before and after the answer
	refused := len(request.Tools) > 0 && c.refusesTools(next.route)
	fields := provider.ReasoningFieldsOf(next.route.Mode)
	call := &provider.Request{
		Model:       model,
		Messages:    request.Messages,
		Tools:       request.Tools,
		Temperature: spec.Temperature(facts, request.Temperature),
		Format:      request.Format,
		Reasoning:   provider.ReasoningRequest{Effort: s.effort},
		Extra:       maps.Clone(s.extra),
		Config:      c.Config,
		CacheScope:  c.Scope,
		DataUse:     dataUse(request.Messages, request.DataUse, c.DataUse, c.taken()),
	}
	if request.Reasoning != nil {
		call.Reasoning.Effort = *request.Reasoning
	}
	if call.Extra == nil {
		call.Extra = map[string]any{}
	}
	maps.Copy(call.Extra, request.Extra)
	// The call asks for the tier from the task Speed setting when the route model has that tier and no call field sets a tier
	if !provider.NamesTier(call.Extra) {
		if tier, err := provider.Tier(s.speed); err == nil && provider.StaticTier(tier) {
			maps.Copy(call.Extra, provider.TierFields(facts, next.route.Mode, tier))
		}
	}
	// A task without an effort setting thinks like the profile model: the effort for that model by name, otherwise the profile effort
	if call.Reasoning.Effort == "" && request.Reasoning == nil && !HasReasoning(call.Extra) {
		if effort, ok := c.Providers.EffortOf(c.Config, model); ok {
			call.Reasoning.Effort = effort
		}
	}
	if forwards(task, spec, next.route) {
		call.MaxTokens = request.MaxTokens
	}
	if call.Format != nil && (slices.Contains(spec.UnsupportedResponseFormats, "json_schema") || facts.Structured == provider.No) {
		call.Format = nil
	}
	// The call leaves out reasoning that the provider refused for the model
	if !facts.Sends(fields.Switch) {
		call.Reasoning.Effort = ""
		for _, field := range reasoningFields {
			delete(call.Extra, field)
		}
	}
	// A route without structured output gets the shape in words
	if request.Format != nil && call.Format == nil {
		call.Messages = instructed(request.Messages, request.Format)
	}
	if call.Reasoning.Effort == "none" && !facts.TurnsOff(fields) {
		call.Reasoning.Effort = "low"
	}
	// The caller's own time wins over the task's, floor and all
	window := request.Timeout
	if window <= 0 {
		window = s.timeout
	}
	stall := min(s.stall, window)
	retries := c.Config.GetInt(auxiliaryconfig.TransientRetries)
	done := map[string]bool{}
	once := func(rung string) bool {
		first := !done[rung]
		done[rung] = true
		return first
	}
	// A parameter rung changed the request, so a later failure of it is judged as one the change did not cure
	spent := func() bool {
		return done["temperature"] || done["format"] || done["floor"] || done["reasoning"] || done["max"]
	}
	local := next.route.Local || spec.Local
	for transient, scheduled := 0, 0; ; {
		watched := c.preCall(ctx, task, next.route, call)
		response, err := c.stream(helping(ctx, task), client, call, window, stall, request.Progress)
		c.postCall(ctx, watched, call, response, err)
		if err == nil {
			if response.Usage != nil && c.Used != nil {
				c.Used(task.Name, next.route, *response.Usage)
			}
			c.Tasks.spend(ctx, c.Config, task.Name, request.For, next.route, response.Usage)
			if len(call.Tools) > 0 && !refused && c.refusesTools(next.route) {
				return Answer{}, spent(), c.toolless(next.route)
			}
			text, err := answer(task, response, request.Raw)
			out := Answer{Text: text, Reasoning: response.Message.GetReasoning(), Calls: response.Message.GetToolCalls(),
				Finish: response.FinishReason, Model: response.Model, Route: next.route}
			if response.Usage != nil {
				out.Usage = *response.Usage
			}
			// A reply with tool calls is a step toward the answer, so only a reply without them must fit the schema. A raw answer is the
			// caller's to read
			if err == nil && request.Format != nil && !request.Raw && len(out.Calls) == 0 {
				out, err = c.shaped(ctx, task, client, call, request, response, out, window, stall)
			}
			return out, spent(), err
		}
		if ctx.Err() != nil {
			return Answer{}, spent(), ctx.Err()
		}
		failure, _ := errors.AsType[*provider.APIError](err)
		text := strings.ToLower(err.Error())
		// The kind retries a refusal on its own schedule, for example an overload that the kind reports. Otherwise the call waits out a rate
		// limit once and briefly
		var retry provider.Retry
		if failure != nil {
			retry = spec.Retry(next.route, facts, failure, scheduled+1, min(cmp.Or(failure.RetryAfter, brief()), 4*time.Second), 1)
		}
		mends := !standing(failure)
		switch {
		case retry.Own && scheduled < retry.Retries:
			scheduled++
			if err := c.pause(ctx, task, next.route, retry, scheduled, err); err != nil {
				return Answer{}, spent(), err
			}
		case transientError(err) && transient < retries && !(task.Critical && spentTimeout(err, local)):
			transient++
			if err := sleep(ctx, min(time.Second<<(transient-1), 8*time.Second)); err != nil {
				return Answer{}, spent(), err
			}
		case paymentError(err) && afford.MatchString(text) && once("afford"):
			limit, ok := credentials.Affordable(text)
			if !ok || call.MaxTokens > 0 && call.MaxTokens <= limit {
				return Answer{}, spent(), err
			}
			call.MaxTokens = limit
		case !retry.Own && sameKey(failure) && once("rate"):
			// A limit that lifts later sends the call to the next route at once
			if failure.RetryAfter > 5*time.Second {
				return Answer{}, spent(), err
			}
			if err := c.pause(ctx, task, next.route, retry, 1, err); err != nil {
				return Answer{}, spent(), err
			}
		case mends && call.Temperature != nil && rejected(failure, text, "temperature") && once("temperature"):
			call.Temperature = nil
			c.learn(next.route, func(learned *provider.Facts) { learned.Refuse(provider.FieldTemperature, provider.RemedyDrop) })
		case mends && call.Format != nil && formatRefused(failure, text) && once("format"):
			call.Format = nil
			call.Messages = instructed(request.Messages, request.Format)
			if capability(text) {
				c.learn(next.route, func(learned *provider.Facts) { learned.Structured = provider.No })
			}
		case mends && reasoningRequired(failure, text) && once("floor"):
			call.Reasoning.Effort = "low"
			for _, field := range reasoningFields {
				delete(call.Extra, field)
			}
			c.learn(next.route, func(learned *provider.Facts) { learned.Refuse(fields.Switch, provider.RemedyOn) })
		case mends && (call.Reasoning.Effort != "" || HasReasoning(call.Extra)) && reasoningRefused(failure, text) && once("reasoning"):
			call.Reasoning.Effort = ""
			for _, field := range reasoningFields {
				delete(call.Extra, field)
			}
			// A refused reasoning field applies to every later call, and a refused value applies only to this call
			if !valueRefused(text) {
				c.learn(next.route, func(learned *provider.Facts) { learned.Refuse(fields.Switch, provider.RemedyDrop) })
			}
		case mends && call.MaxTokens > 0 && capRefused(failure, text) && once("max"):
			call.MaxTokens = 0
		default:
			return Answer{}, spent(), err
		}
	}
}

// answer returns the reply text without thinking blocks. When the reply has no text and no tool calls, answer returns the reasoning
// instead, but a raw answer keeps the text alone
func answer(task Task, response *provider.Response, raw bool) (string, error) {
	message := response.Message
	text := strings.TrimSpace(message.GetText())
	if text == shim && len(message.GetToolCalls()) == 0 {
		return "", &provider.APIError{Kind: provider.ErrEmptyResponse, Message: fmt.Sprintf("A router in front of the provider gave up waiting "+
			"for the helper job %s and sent a stand-in instead of an answer.", cmp.Or(task.Title, task.Name)), Own: true}
	}
	if raw || text != "" || len(message.GetToolCalls()) > 0 {
		return text, nil
	}
	return strings.TrimSpace(message.GetReasoning()), nil
}

// stream streams the reply and stops it when no output arrives within the window, when the reply stalls for the stall time after it
// started, or at the ceiling. Each stretch a server spends reading the prompt pushes the window and the ceiling back by its length and
// counts as progress, so a long prompt read on a server of this computer is never stopped for the time it takes
func (c *Client) stream(ctx context.Context, client provider.Client, call *provider.Request, window, stall time.Duration, progress func()) (*provider.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	start := time.Now()
	ceiling := max(10*time.Minute, 4*window)
	var mu sync.Mutex
	started, finished := false, false
	// When the first output is due, and when the call ends at the latest
	due, last := start.Add(window), start.Add(ceiling)
	var hard, idle *time.Timer
	mu.Lock()
	hard = time.AfterFunc(ceiling, func() {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return
		}
		if left := time.Until(last); left > 0 {
			hard.Reset(left)
			return
		}
		cancel(&timeout{text: fmt.Sprintf("The helper model was still answering after %s, past its time limit, so it was stopped.",
			strs.Span(last.Sub(start).Round(time.Second)))})
	})
	idle = time.AfterFunc(window, func() {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return
		}
		if !started {
			if left := time.Until(due); left > 0 {
				idle.Reset(left)
				return
			}
			cancel(&timeout{text: fmt.Sprintf("The helper model gave no output within %s.", strs.Span(max(due.Sub(start).Round(time.Second),
				time.Second))), full: true})
			return
		}
		elapsed := time.Since(start)
		cancel(&timeout{text: fmt.Sprintf("The helper model stopped giving output for %s, after %s, so it was stopped.",
			strs.Span(max(stall.Round(100*time.Millisecond), 100*time.Millisecond)), strs.Span(max(elapsed.Round(100*time.Millisecond), 100*time.Millisecond)))})
	})
	mu.Unlock()
	defer func() {
		mu.Lock()
		finished = true
		mu.Unlock()
		hard.Stop()
		idle.Stop()
	}()
	ctx = transport.WithReading(ctx, func(spent time.Duration) {
		mu.Lock()
		last = last.Add(spent)
		if !started {
			due = due.Add(spent)
		}
		mu.Unlock()
		if progress != nil {
			progress()
		}
	})
	response, err := client.Stream(ctx, call, func(event provider.StreamEvent) error {
		// Only output restarts the stall clock. A wire report about the wait never restarts the clock
		if !event.Delivers() {
			return nil
		}
		mu.Lock()
		started = true
		idle.Reset(stall)
		mu.Unlock()
		if progress != nil {
			progress()
		}
		return nil
	})
	var late *timeout
	if cause := context.Cause(ctx); err != nil && errors.As(cause, &late) {
		return nil, late
	}
	return response, err
}

// brief returns the wait for a rate limit when the provider does not state a wait: a second plus up to half a second at random, so the
// calls from many sessions spread out
func brief() time.Duration {
	return time.Second + time.Duration(rand.Float64()*float64(time.Second/2))
}

// pause waits out retry n for the call on the route that failed with err. Whoever watches the calls sees the wait line until the call
// continues
func (c *Client) pause(ctx context.Context, task Task, route provider.Route, retry provider.Retry, attempt int, err error) error {
	log.Warn().Msgf("Retrying helper call in %ss (attempt %d/%d) task=%s provider=%s model=%s policy=%s error=%s",
		strconv.FormatFloat(retry.Wait.Seconds(), 'f', -1, 64), attempt, retry.Retries, task.Name, route.Provider, route.Model,
		retry.Policy, err)
	if c.Waiting != nil {
		c.Waiting(cmp.Or(task.Title, task.Name) + ": " + retry.Line(attempt))
		defer c.Waiting("")
	}
	return sleep(ctx, retry.Wait)
}

// sleep waits for the duration and returns the context error when the context ends first
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// forwards reports whether the route gets the output cap from the caller: a task that asks for it everywhere, a kind that takes it, and
// the APIs that need one. On other routes the provider cap applies, because a tight cap cuts reasoning models off
func forwards(task Task, spec provider.Spec, route provider.Route) bool {
	return task.Capped || spec.ForwardMaxTokens || route.Mode == provider.ModeAnthropicMessages ||
		strings.Contains(strings.ToLower(route.BaseURL), "/anthropic") || route.Mode == provider.ModeGeminiNative
}

// transientError reports whether a failure is brief and passes when the same route gets the call again: a timeout of the call, an empty
// reply, or a refusal the classifier reads as a passing outage that it would send again. A failure no classifier read is judged by its kind
// and status
func transientError(err error) bool {
	if _, ok := errors.AsType[*timeout](err); ok {
		return true
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
		return false
	case failure.Kind == provider.ErrEmptyResponse:
		return true
	case failure.Reason != "":
		return failure.Reason.Transient() && failure.Retryable()
	}
	return failure.Kind == provider.ErrNetwork || failure.StatusCode == 408 || failure.StatusCode >= 500
}

// spentTimeout reports a timeout that a critical task does not wait out again on the same route: a stall once the reply began, the
// ceiling, the transport's own timeout, or a server of this computer silent for the whole time limit. A remote model silent until the limit
// is asked once more, since its stream may have died at the start
func spentTimeout(err error, local bool) bool {
	if late, ok := errors.AsType[*timeout](err); ok {
		return !late.full || local
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	return ok && failure.Transport == "timeout"
}

// paymentError reports whether a failure benches the provider for want of credit: the classifier's billing reason or a spent quota window,
// and for a failure no classifier read, a 402 or a quota kind
func paymentError(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
		return false
	case failure.Reason != "":
		return failure.Reason == provider.ReasonBilling || failure.QuotaWindow
	}
	return failure.StatusCode == 402 || failure.Kind == provider.ErrQuota
}

// sameKey reports a rate limit that the same key waits out once and briefly: a limit the verdict sends again, never a spent quota window
func sameKey(failure *provider.APIError) bool {
	switch {
	case failure == nil:
		return false
	case failure.Reason != "":
		return failure.Reason == provider.ReasonRateLimit && failure.Retryable() && !failure.QuotaWindow
	}
	return failure.Kind == provider.ErrRateLimit && failure.StatusCode != 402
}

// standing reports a refusal that no rung changing the request cures: of the content or its data use, of the reasoning effort by the
// account's own settings, or of a request that was cancelled
func standing(failure *provider.APIError) bool {
	return failure != nil && (failure.Reason.PolicyRefusal() || failure.Reason == provider.ReasonReasoningConfig ||
		failure.Reason == provider.ReasonCancelled)
}

// fallbackReason returns why a failed call should try the next route, as the classifier's verdict and the facts it found say. spent says a
// parameter rung changed the request before it failed. It returns an empty string when no other route would do better
func fallbackReason(err error, spent bool) string {
	// A provider that is set and can't take the call now is read as the request it would refuse: a limit, a want of credit, or a sign-in
	// or setup problem
	if unavailable, ok := errors.AsType[*Unavailable](err); ok {
		switch unavailable.stop() {
		case credentials.StopWaiting:
			return reasonRateLimit
		case credentials.StopBilling:
			return reasonBilling
		}
		return reasonAuth
	}
	if _, ok := errors.AsType[*timeout](err); ok {
		return reasonTimeout
	}
	if _, ok := errors.AsType[*noTools](err); ok {
		return reasonModel
	}
	var syntax *json.SyntaxError
	var unshaped *Unshaped
	if errors.As(err, &syntax) || errors.As(err, &unshaped) {
		return reasonInvalid
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	switch {
	case !ok:
		return ""
	case failure.Fallback != nil && !*failure.Fallback:
		// A plugin or a hook turned the fallback down
		return ""
	case paymentError(failure):
		return reasonPayment
	case failure.Reason == "":
		return kindReason(failure.Kind)
	case failure.Reason == provider.ReasonTimeout && failure.Transport == "connection":
		return reasonConnection
	case failure.Reason == provider.ReasonTimeout:
		return reasonTimeout
	}
	if label, ok := labels[failure.Reason]; ok {
		return label
	}
	structured := ""
	if failure.Structured {
		structured = reasonStructured
	}
	// A refusal of the content itself, and a failure the verdict neither sends again nor elsewhere, follow the request to every provider
	if failure.Reason == provider.ReasonContentPolicy || !resends(failure) && !failure.FallsBack() {
		return ""
	}
	rejects := rejectsParameter(failure, strings.ToLower(err.Error()))
	switch {
	case (rejects || slices.Contains(shapes, failure.Reason) && !failure.RouteRejects) && spent:
		return reasonModel
	case rejects:
		return ""
	case slices.Contains(shapes, failure.Reason) && !failure.RouteRejects:
		return structured
	case failure.RouteRejects:
		return reasonModel
	case failure.FallsBack():
		return strings.ReplaceAll(string(failure.Reason), "_", " ")
	}
	return structured
}

// kindReason returns the fallback reason of a failure that no classifier gave a reason, read from its kind
func kindReason(kind provider.ErrorKind) string {
	switch kind {
	case provider.ErrAuth:
		return reasonAuth
	case provider.ErrRateLimit:
		return reasonRateLimit
	case provider.ErrNetwork:
		return reasonConnection
	case provider.ErrEmptyResponse:
		return reasonInvalid
	case provider.ErrServer:
		return reasonServer
	case provider.ErrModelNotFound:
		return reasonMissing
	}
	return ""
}

// passing reports a fallback reason that passes with time, for which the calls skip the part of the backend it struck for a while
func passing(why string) bool {
	return why == reasonRateLimit || why == reasonConnection || why == reasonInvalid || why == reasonServer || why == reasonOverloaded
}

// resends reports whether the verdict sends the same request again, a request that a compressed context cures counted
func resends(failure *provider.APIError) bool {
	switch {
	case failure.Retry != nil:
		return *failure.Retry
	case failure.Reason != "":
		return failure.Hints.Retry
	}
	return failure.Retryable() || failure.Compressible()
}

// rejectsParameter reports whether a refusal names a request field that a parameter rung leaves out: the temperature, the reply format,
// the reasoning or the output cap
func rejectsParameter(failure *provider.APIError, text string) bool {
	return rejected(failure, text, "temperature") || formatRefused(failure, text) || reasoningRequired(failure, text) ||
		reasoningRefused(failure, text) || capRefused(failure, text)
}

// rejected reports whether a provider turned down the named request field
func rejected(failure *provider.APIError, text, field string) bool {
	return failure != nil && strings.Contains(text, field) && contains(transport.UnsupportedParam, text)
}

// formatRefused reports whether a provider turned down the reply format: a grammar that did not compile, a Gemini format field, or a
// format field named beside a schema or an unsupported marker
func formatRefused(failure *provider.APIError, text string) bool {
	if !bounded(failure) {
		return false
	}
	format := strings.Contains(text, "response_format") || strings.Contains(text, "output_config") || strings.Contains(text, "text.format")
	return contains(grammarWords, text) || contains(schemaFields, text) || format && (strings.Contains(text, "json_schema") ||
		strings.Contains(text, "unavailable") || contains(transport.UnsupportedParam, text))
}

// capability reports whether a refusal concerns a capability, which the route refuses again every time, rather than the sent schema
func capability(text string) bool {
	return contains(capabilityWords, text) && !strings.Contains(text, "invalid schema")
}

// capRefused reports whether a provider turned down the output cap: the refusal names a cap field, or names an unsupported parameter in
// its words or its code
func capRefused(failure *provider.APIError, text string) bool {
	return strings.Contains(text, "max_tokens") || strings.Contains(text, "max_completion_tokens") || strings.Contains(text, "unsupported_parameter") ||
		failure != nil && strings.EqualFold(strings.TrimSpace(failure.Code), "unsupported_parameter")
}

// bounded reports a refusal of the request itself: one with no HTTP status, a 400 or a 422
func bounded(failure *provider.APIError) bool {
	return failure != nil && (failure.StatusCode == 0 || failure.StatusCode == 400 || failure.StatusCode == 422)
}

// ReasoningRequired reports whether the failure says that the model always reasons, or lists the reasoning levels that the model takes
func ReasoningRequired(err error) bool {
	failure, _ := errors.AsType[*provider.APIError](err)
	return err != nil && reasoningRequired(failure, err.Error())
}

// ReasoningRefused reports whether the failure turns down the request reasoning fields
func ReasoningRefused(err error) bool {
	failure, _ := errors.AsType[*provider.APIError](err)
	return err != nil && reasoningRefused(failure, err.Error())
}

// reasoningRequired reports whether a provider said that its model always reasons, or listed the reasoning levels that the model takes
func reasoningRequired(failure *provider.APIError, text string) bool {
	return bounded(failure) && transport.ReasoningRequiredRefusal(text)
}

// reasoningRefused reports whether a provider turned down the reasoning fields
func reasoningRefused(failure *provider.APIError, text string) bool {
	return bounded(failure) && transport.ReasoningFieldRefusal(text)
}

// valueRefused reports whether a refusal concerns the value sent rather than the field that contained it
func valueRefused(text string) bool {
	return transport.ReasoningLevelRefusal(text) || contains(valueWords, strings.ToLower(text))
}

// HasReasoning reports whether the extra fields carry a reasoning field
func HasReasoning(extra map[string]any) bool {
	for _, field := range reasoningFields {
		if _, ok := extra[field]; ok {
			return true
		}
	}
	return false
}

// contains reports whether the text has any word from the list
func contains(words []string, text string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// dataUse returns the data use limits a call asks of the provider: those its messages carry, then those of each list, sorted and each
// once. nil for none
func dataUse(messages []*sessionsv1.Message, lists ...[]string) []string {
	var out []string
	add := func(uses []string) {
		for _, use := range uses {
			if use = strings.TrimSpace(use); use != "" {
				out = append(out, use)
			}
		}
	}
	for _, m := range messages {
		add(m.GetDataUse())
	}
	for _, list := range lists {
		add(list)
	}
	slices.Sort(out)
	return slices.Compact(out)
}
