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

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Fallback reason strings explaining why a failed call advances to the next route.
const (
	reasonAuth    = "auth error"
	reasonPayment = "payment error"
	// reasonBilling indicates all accounts on the provider are out of credit; treated like a rate limit without quarantine.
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
	// reasonStructured indicates an error without an HTTP status that included a structured error body.
	reasonStructured = "structured provider error"
)

// labels maps retryable provider error reasons to fallback reasons.
var labels = sync.OnceValue(func() map[provider.Reason]string {
	return map[provider.Reason]string{
		provider.ReasonAuth: reasonAuth, provider.ReasonAuthPermanent: reasonAuth, provider.ReasonBilling: reasonPayment,
		provider.ReasonRateLimit: reasonRateLimit, provider.ReasonUpstreamRateLimit: reasonRateLimit, provider.ReasonModelNotFound: reasonMissing,
		provider.ReasonEntitlement: reasonModel, provider.ReasonIncomplete: reasonInvalid, provider.ReasonOverloaded: reasonOverloaded,
		provider.ReasonServerError: reasonServer, provider.ReasonLongContextTier: reasonLongTier,
	}
})

// shapes lists request-shape failure reasons that only benefit from fallback after a parameter rung modified the request.
var shapes = []provider.Reason{provider.ReasonFormat, provider.ReasonRoleAlternation, provider.ReasonToolMedia,
	provider.ReasonReasoningMandatory, provider.ReasonGrammar, provider.ReasonImageTooLarge, provider.ReasonImageCorrupt,
	provider.ReasonEncrypted, provider.ReasonThinkingSignature, provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge,
	provider.ReasonLongContextBeta}

// shim is the placeholder text some routers return when an upstream connection times out.
const shim = "Connect timeout, please try again later."

// reasoningFields lists request extra-body keys associated with reasoning configuration.
var reasoningFields = []string{"reasoning", "reasoning_effort", "thinking", "thinking_config", "thinkingconfig", "thinking_budget", "thinkingbudget",
	"enable_thinking", "think", "verbosity"}

// Markers for rejected response formats from grammar compilers or native Gemini schema fields.
var (
	grammarWords = []string{"guided_grammar", "xgrammar", "compile_grammar_error"}
	schemaFields = []string{"response mime type", "response_schema", "response_json_schema"}
)

// Error substrings indicating an unsupported feature or parameter rather than an invalid JSON schema.
var capabilityWords = []string{"unavailable", "does not support", "doesn't support", "not supported", "unsupported parameter",
	"unsupported_parameter", "unknown parameter", "unrecognized request argument", "unrecognized parameter", "extra inputs are not permitted"}

// Error substrings indicating a rejected reasoning parameter value.
var valueWords = []string{"invalid_reasoning_effort", "unsupported value", "invalid value"}

var afford = lazyRegexp(`(?i)can only afford\s+[0-9]`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// timeout represents a call deadline or stall timeout. full is true if no output arrived before timing out.
type timeout struct {
	text string
	full bool
}

func (t *timeout) Error() string { return t.text }

// Timeout reports true so timeout checks treat stall timeouts the same as deadline timeouts.
func (t *timeout) Timeout() bool { return true }

// noTools indicates a route's model does not support tool calls when tools were supplied.
type noTools struct{ text string }

func (e *noTools) Error() string { return e.text }

// toolless constructs a noTools error using the configured provider display label.
func (c *Client) toolless(route provider.Route) error {
	label := route.Provider
	if instance, ok := c.Providers.Instance(c.Config, route.Provider); ok {
		label = instance.Label()
	}
	return &noTools{text: fmt.Sprintf("%s on %s can't call tools, but this call includes tools. Pick a model that supports tools "+
		"for the job under Helper models in /settings.", route.Model, label)}
}

// refusesTools reports whether learned model facts indicate the route does not support tool calls.
func (c *Client) refusesTools(route provider.Route) bool {
	catalog := c.Tasks.catalog()
	return catalog != nil && catalog.Learned(c.Config, route).Tools == provider.No
}

// attempt executes a call on a single route, applying transient retries, parameter downgrades, and tool-support guards.
func (c *Client) attempt(ctx context.Context, task Task, s settings, next candidate, request Request) (Answer, bool, error) {
	if next.refused != nil {
		return Answer{}, false, next.refused
	}
	// Refresh credentials on the session's main provider in case a token was rotated.
	next.route = c.live(next.route)
	client, err := c.Transports.Client(next.route)
	if err != nil {
		return Answer{}, false, err
	}
	spec, _ := c.Providers.RouteSpec(next.route)
	model := next.route.Model
	// Incorporate previously learned model capabilities and refusals.
	facts := c.facts(ctx, next.route)
	if len(request.Tools) > 0 && facts.Tools == provider.No {
		return Answer{}, false, c.toolless(next.route)
	}
	// Track whether tools were already known unsupported so we can detect if the transport strips them mid-call.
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
	// Apply the configured speed tier unless the request already specifies a tier field.
	if !provider.NamesTier(call.Extra) {
		if tier, err := provider.Tier(s.speed); err == nil && provider.StaticTier(tier) {
			maps.Copy(call.Extra, provider.TierFields(facts, next.route.Mode, tier))
		}
	}
	// Fall back to the profile or model reasoning effort when neither task nor request specifies one.
	if call.Reasoning.Effort == "" && request.Reasoning == nil && !HasReasoning(call.Extra) {
		if effort, ok := c.Providers.EffortOf(c.Config, model); ok {
			call.Reasoning.Effort = effort
		}
	}
	if forwards(task, spec, next.route, c.Providers) {
		call.MaxTokens = request.MaxTokens
	}
	if call.Format != nil && (slices.Contains(spec.UnsupportedResponseFormats, "json_schema") || facts.Structured == provider.No) {
		call.Format = nil
	}
	// Strip reasoning fields if learned facts mark them unsupported.
	if !facts.Sends(fields.Switch) {
		call.Reasoning.Effort = ""
		for _, field := range reasoningFields {
			delete(call.Extra, field)
		}
	}
	// Append schema instructions to the prompt when native structured output is unavailable.
	if request.Format != nil && call.Format == nil {
		call.Messages = instructed(request.Messages, request.Format)
	}
	if call.Reasoning.Effort == "none" && !facts.TurnsOff(fields) {
		call.Reasoning.Effort = "low"
	}
	// Request-level timeout overrides task timeout and floor.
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
	// spent reports whether a parameter rung altered the request before failure.
	spent := func() bool {
		return done["temperature"] || done["format"] || done["floor"] || done["reasoning"] || done["max"]
	}
	local := next.route.Local || spec.Local
	affordable := afford()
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
			// Skip schema validation on intermediate tool-call turns and on raw responses.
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
		// Use provider-specific retry schedules when specified; otherwise wait briefly once on a same-key rate limit.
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
		case paymentError(err) && affordable.MatchString(text) && once("afford"):
			limit, ok := credentials.Affordable(text)
			if !ok || call.MaxTokens > 0 && call.MaxTokens <= limit {
				return Answer{}, spent(), err
			}
			call.MaxTokens = limit
		case !retry.Own && sameKey(failure) && once("rate"):
			// Fall back immediately when Retry-After exceeds 5 seconds.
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
			// Persist dropped reasoning fields across calls, but treat rejected values as single-call failures.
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

// answer extracts response text, falling back to reasoning text when raw is false and there is no text or tool calls.
func answer(task Task, response *provider.Response, raw bool) (string, error) {
	message := response.Message
	text := strings.TrimSpace(message.GetText())
	if text == shim && len(message.GetToolCalls()) == 0 {
		return "", &provider.APIError{Kind: provider.ErrEmptyResponse, Message: fmt.Sprintf("A router in front of the provider timed out "+
			"waiting for helper job %s and returned a placeholder response.", cmp.Or(task.Title, task.Name)), Own: true}
	}
	if raw || text != "" || len(message.GetToolCalls()) > 0 {
		return text, nil
	}
	return strings.TrimSpace(message.GetReasoning()), nil
}

// stream executes client.Stream with response, stall, and ceiling timers, extending deadlines while prompt reading is reported.
func (c *Client) stream(ctx context.Context, client provider.Client, call *provider.Request, window, stall time.Duration, progress func()) (*provider.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	start := time.Now()
	ceiling := max(10*time.Minute, 4*window)
	var mu sync.Mutex
	started, finished := false, false
	// Deadlines for first output (due) and overall completion (last).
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
		cancel(&timeout{text: fmt.Sprintf("The helper model exceeded its %s time limit and was stopped.",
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
			cancel(&timeout{text: fmt.Sprintf("The helper model produced no output within %s.", strs.Span(max(due.Sub(start).Round(time.Second),
				time.Second))), full: true})
			return
		}
		elapsed := time.Since(start)
		cancel(&timeout{text: fmt.Sprintf("The helper model stalled for %s after running for %s and was stopped.",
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
		// Only actual output resets the stall timer; status/keepalive events do not.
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

// brief returns a jittered 1-1.5s delay for rate-limit retries without an explicit Retry-After header.
func brief() time.Duration {
	return time.Second + time.Duration(rand.Float64()*float64(time.Second/2))
}

// pause logs and waits before retrying a call, updating the Waiting callback while sleeping.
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

// sleep waits for d or until ctx is canceled.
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

// forwards reports whether MaxTokens should be sent on this route: the task caps its output, the kind asks for it, or the route speaks,
// or a registered kind declares its address to require, a format whose requests always carry an output cap.
func forwards(task Task, spec provider.Spec, route provider.Route, kinds *provider.Registry) bool {
	capped := func(mode provider.APIMode) bool {
		return mode == provider.ModeAnthropicMessages || mode == provider.ModeGeminiNative
	}
	return task.Capped || spec.ForwardMaxTokens || capped(route.Mode) || kinds != nil && capped(kinds.Claim(route.BaseURL).Mode)
}

// transientError reports whether err is a temporary failure worth retrying on the same route.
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

// spentTimeout reports whether a timeout should skip further retries on the same route for critical tasks.
func spentTimeout(err error, local bool) bool {
	if late, ok := errors.AsType[*timeout](err); ok {
		return !late.full || local
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	return ok && failure.Transport == "timeout"
}

// paymentError reports whether err indicates exhausted credits or quota.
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

// sameKey reports whether failure is a retryable non-quota rate limit.
func sameKey(failure *provider.APIError) bool {
	switch {
	case failure == nil:
		return false
	case failure.Reason != "":
		return failure.Reason == provider.ReasonRateLimit && failure.Retryable() && !failure.QuotaWindow
	}
	return failure.Kind == provider.ErrRateLimit && failure.StatusCode != 402
}

// standing reports whether failure is a policy, reasoning-config, or cancellation error that parameter changes cannot fix.
func standing(failure *provider.APIError) bool {
	return failure != nil && (failure.Reason.PolicyRefusal() || failure.Reason == provider.ReasonReasoningConfig ||
		failure.Reason == provider.ReasonCancelled)
}

// fallbackReason returns the reason to try another route after a failure, or "" if fallback would not help.
func fallbackReason(err error, spent bool) string {
	// Map local pre-flight credential unavailability to an equivalent fallback reason.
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
		// Fallback explicitly disabled by a plugin or hook.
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
	if label, ok := labels()[failure.Reason]; ok {
		return label
	}
	structured := ""
	if failure.Structured {
		structured = reasonStructured
	}
	// Content policy errors and non-retryable errors apply across all providers.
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

// kindReason maps an unclassified ErrorKind to a fallback reason.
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

// passing reports whether a fallback reason is temporary and warrants short-term route quarantine.
func passing(why string) bool {
	return why == reasonRateLimit || why == reasonConnection || why == reasonInvalid || why == reasonServer || why == reasonOverloaded
}

// resends reports whether the error hints suggest retrying the same request (including after context compaction).
func resends(failure *provider.APIError) bool {
	switch {
	case failure.Retry != nil:
		return *failure.Retry
	case failure.Reason != "":
		return failure.Hints.Retry
	}
	return failure.Retryable() || failure.Compressible()
}

// rejectsParameter reports whether failure indicates an unsupported temperature, format, reasoning, or max-tokens field.
func rejectsParameter(failure *provider.APIError, text string) bool {
	return rejected(failure, text, "temperature") || formatRefused(failure, text) || reasoningRequired(failure, text) ||
		reasoningRefused(failure, text) || capRefused(failure, text)
}

// rejected reports whether an error indicates the given field is not supported.
func rejected(failure *provider.APIError, text, field string) bool {
	return failure != nil && strings.Contains(text, field) && contains(transport.UnsupportedParam, text)
}

// formatRefused reports whether the provider rejected the structured output format.
func formatRefused(failure *provider.APIError, text string) bool {
	if !bounded(failure) {
		return false
	}
	format := strings.Contains(text, "response_format") || strings.Contains(text, "output_config") || strings.Contains(text, "text.format")
	return contains(grammarWords, text) || contains(schemaFields, text) || format && (strings.Contains(text, "json_schema") ||
		strings.Contains(text, "unavailable") || contains(transport.UnsupportedParam, text))
}

// capability reports whether the error rejects a route capability rather than the schema itself.
func capability(text string) bool {
	return contains(capabilityWords, text) && !strings.Contains(text, "invalid schema")
}

// capRefused reports whether the provider rejected max_tokens or max_completion_tokens.
func capRefused(failure *provider.APIError, text string) bool {
	return strings.Contains(text, "max_tokens") || strings.Contains(text, "max_completion_tokens") || strings.Contains(text, "unsupported_parameter") ||
		failure != nil && strings.EqualFold(strings.TrimSpace(failure.Code), "unsupported_parameter")
}

// bounded reports whether an APIError is a 400, 422, or unstatused client error.
func bounded(failure *provider.APIError) bool {
	return failure != nil && (failure.StatusCode == 0 || failure.StatusCode == 400 || failure.StatusCode == 422)
}

// ReasoningRequired reports whether err indicates the model requires reasoning to be enabled.
func ReasoningRequired(err error) bool {
	failure, _ := errors.AsType[*provider.APIError](err)
	return err != nil && reasoningRequired(failure, err.Error())
}

// ReasoningRefused reports whether err indicates the provider rejected reasoning request fields.
func ReasoningRefused(err error) bool {
	failure, _ := errors.AsType[*provider.APIError](err)
	return err != nil && reasoningRefused(failure, err.Error())
}

// reasoningRequired reports whether the provider error requires reasoning to be enabled.
func reasoningRequired(failure *provider.APIError, text string) bool {
	return bounded(failure) && transport.ReasoningRequiredRefusal(text)
}

// reasoningRefused reports whether the provider error rejected reasoning fields.
func reasoningRefused(failure *provider.APIError, text string) bool {
	return bounded(failure) && transport.ReasoningFieldRefusal(text)
}

// valueRefused reports whether the error rejected the reasoning effort value rather than the field itself.
func valueRefused(text string) bool {
	return transport.ReasoningLevelRefusal(text) || contains(valueWords, strings.ToLower(text))
}

// HasReasoning reports whether extra contains any known reasoning field.
func HasReasoning(extra map[string]any) bool {
	for _, field := range reasoningFields {
		if _, ok := extra[field]; ok {
			return true
		}
	}
	return false
}

// contains reports whether text contains any substring from words.
func contains(words []string, text string) bool {
	for _, word := range words {
		if strings.Contains(text, word) {
			return true
		}
	}
	return false
}

// dataUse merges, sorts, and deduplicates data-use restriction tags from messages and slices.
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
