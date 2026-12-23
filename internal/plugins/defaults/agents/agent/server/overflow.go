package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// unexplainedShare is the fraction of the known window below which a local server's size refusal is treated as unexplained.
	unexplainedShare = 0.5
	// nativeMargin and nativeShare reserve headroom below the local compaction trigger.
	nativeMargin = 8192
	nativeShare  = 0.8
	// recoveryPause delays retries after emergency compression.
	recoveryPause = 2 * time.Second
)

// nativeField is the request parameter enabling provider-side context compaction.
const nativeField = "context_management"

// quotedCount matches four or more consecutive digits in size error messages.
var quotedCount = lazyRegexp(`\p{Nd}{4,}`)

// recovery indicates the action taken after a provider size refusal.
type recovery int

const (
	// Refusal was not size-related, so handle elsewhere.
	unrecovered recovery = iota
	// Request was reduced, so retry the call.
	retried
	// Turn must end with the returned reply.
	ended
)

// recover attempts to recover from a provider size or context refusal by clamping output caps, updating window limits, shrinking images,
// or compressing history.
func (a *Agent) recover(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, failure error,
	request []*sessionsv1.Message, tokens int) (recovery, string, error) {
	reasoning := a.facts(ctx, settings, env.Route).Reasoning
	refusal := contexts.Refused(failure, contexts.Load{Tokens: tokens, Window: env.Window, Messages: len(request),
		Reasons: reasoning.Known && reasoning.Takes})
	apiErr, _ := errors.AsType[*provider.APIError](failure)
	message := ""
	if apiErr != nil {
		message = apiErr.Message
	}
	if nativeRejected(failure) {
		r.mu.Lock()
		off := r.cx.nativeOff
		r.cx.nativeOff = true
		r.mu.Unlock()
		// Record refusal so future requests on this model do not send native compaction.
		a.learn(settings, env.Route, func(learned *provider.Facts) {
			learned.Refuse(nativeField, provider.RemedyDrop)
			learned.Compacts = provider.No
		})
		if !off {
			a.tell(r, "The provider does not summarize sessions on this model automatically, so icebath summarizes them. Trying again.")
			return retried, "", nil
		}
	}
	model := env.Route.Model
	if wrapped(apiErr) {
		return a.recoverLength(ctx, r, settings, env, engine, message, request, tokens, model, overflowReason(failure, provider.ReasonContextOverflow))
	}
	// With compression disabled, still allow output-cap clamping when the refusal is for reply length.
	if pressure(refusal) && !settings.GetBool(contextsconfig.Enabled) && !outputRefusal(message) {
		a.warn(r, "The session is too long for the model, and Shorten long sessions is off, so it is not summarized.\nType /compress to summarize "+
			"it now, /new to start a new session, pick a model with a bigger context window, or remove attachments.")
		log.Error().Str("session", r.sessionID()).Str("refusal", string(refusal)).
			Msg("Provider refused request size while automatic compression is disabled")
		if apiErr != nil {
			return ended, "", &unshortened{text: agentfailure.Site(agentfailure.CompressionOff, agentfailure.Fields{Model: model}), failure: apiErr}
		}
		return ended, agentfailure.Site(agentfailure.CompressionOff, agentfailure.Fields{Model: model}), nil
	}
	switch refusal {
	case contexts.ImageTooLarge:
		limit := contexts.ImageLimit(message)
		r.mu.Lock()
		first := r.cx.shrink == 0
		r.mu.Unlock()
		if first {
			if _, changed := contexts.ShrinkImages(request, limit); changed {
				r.mu.Lock()
				r.cx.shrink = limit
				r.mu.Unlock()
				a.tell(r, "An image was larger than the provider allows, so icebath shrank the images. Trying again.")
				return retried, "", nil
			}
			log.Info().Str("session", r.sessionID()).
				Msg("Image-shrink recovery made no changes, so fallback models are tried")
		}
		// No further image shrinkage is possible, so fail over.
		return a.fallBack(ctx, r, settings, env.Route, failure, refusedAgain), "", nil
	case contexts.TooLarge:
		return a.recoverTooLarge(ctx, r, settings, env, engine, request, tokens, model, overflowReason(failure, provider.ReasonPayloadTooLarge))
	case contexts.Overflow:
		return a.recoverLength(ctx, r, settings, env, engine, message, request, tokens, model, overflowReason(failure, provider.ReasonContextOverflow))
	case contexts.LongTier:
		return a.recoverTier(ctx, r, settings, env, engine, failure, request, tokens)
	}
	return unrecovered, "", nil
}

// unshortened wraps a size refusal with the user message when automatic compression is disabled.
type unshortened struct {
	text    string
	failure *provider.APIError
}

func (e *unshortened) Error() string { return e.text }

func (e *unshortened) Unwrap() error { return e.failure }

// pressure reports whether refusal is a context or payload size error.
func pressure(refusal contexts.Refusal) bool {
	return refusal == contexts.Overflow || refusal == contexts.TooLarge || refusal == contexts.LongTier
}

// outputRefusal reports whether message indicates a reply-length limit rather than context size.
func outputRefusal(message string) bool {
	_, stated := models.OutputBudget(message)
	return stated || models.OutputCapError(message)
}

// tierLimit returns the window a long-context tier refusal limits the session to, from what the provider states: the request size its
// pricing bills at a higher rate, else the size of the last request it accepted on the route, else half of the request it refused. Each
// further refusal reads a smaller request, so the limit keeps falling until a request fits. It returns 0 when nothing is known.
func (a *Agent) tierLimit(ctx context.Context, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int) int {
	if price := a.facts(ctx, settings, env.Route).Price; price != nil {
		if threshold := price.At(time.Now()).Threshold; threshold > 0 {
			return threshold
		}
	}
	if accepted := engine.Status().LastPrompt; accepted > 0 && (tokens <= 0 || accepted < tokens) {
		return accepted
	}
	return max(tokens/2, 0)
}

// recoverTier caps the session window to the account's long-context tier limit and compresses history.
func (a *Agent) recoverTier(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, failure error,
	request []*sessionsv1.Message, tokens int) (recovery, string, error) {
	limit := a.tierLimit(ctx, settings, env, engine, tokens)
	// Bound unknown windows to the tier limit as well.
	old := env.Window
	capped := limit > 0 && (old <= 0 || old > limit)
	if capped {
		r.mu.Lock()
		r.boundTo(env.Route)
		r.cx.tierCap = limit
		r.mu.Unlock()
		env.Window = limit
		engine.Bind(env)
		log.Warn().Str("session", r.sessionID()).Int("from", old).Int("to", limit).
			Msg("Long-context tier requires extra usage, so the session window is clamped")
	}
	r.mu.Lock()
	r.cx.attempts++
	attempts := r.cx.attempts
	r.mu.Unlock()
	if attempts > max(settings.GetInt(contextsconfig.MaxAttempts), 1) {
		log.Warn().Str("session", r.sessionID()).Msg("Long-context tier refused request after maximum compression attempts")
		return a.fallBack(ctx, r, settings, env.Route, failure, "the account's tier does not cover requests this long"), "", nil
	}
	done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "overflow", tokens: tokens,
		overflow: overflowReason(failure, provider.ReasonLongContextTier)})
	if err != nil {
		return ended, "", err
	}
	if done.stored && len(done.after) < len(done.before) || capped {
		switch {
		case capped && old > 0:
			a.tell(r, fmt.Sprintf("The account's tier does not cover requests this long without extra usage, so the session is limited to %s tokens, "+
				"down from %s. Trying again.", strs.Thousands(limit), strs.Thousands(old)))
		case capped:
			a.tell(r, fmt.Sprintf("The account's tier does not cover requests this long without extra usage, so the session is limited to %s tokens. "+
				"Trying again.", strs.Thousands(limit)))
		default:
			a.tell(r, retryMessagesStatus(len(done.before), len(done.after)))
		}
		pause(ctx, recoveryPause)
		// Force token preflight on the next request after a provider size refusal.
		r.mu.Lock()
		r.cx.overflow = true
		r.mu.Unlock()
		return retried, "", nil
	}
	log.Warn().Str("session", r.sessionID()).Int("messages", len(request)).Int("tokens", tokens).
		Msg("Clamping session to long-context tier made no room, so fallback models are tried")
	return a.fallBack(ctx, r, settings, env.Route, failure, "the account's tier does not cover requests this long"), "", nil
}

// fallBack switches to the next fallback model when request reduction cannot resolve the refusal.
func (a *Agent) fallBack(ctx context.Context, r *run, settings *config.Config, route provider.Route, failure error, reason string) recovery {
	apiErr, ok := errors.AsType[*provider.APIError](failure)
	if !ok || apiErr.Fallback != nil && !*apiErr.Fallback || !a.fallbackLeft(r, settings) {
		return unrecovered
	}
	a.tell(r, cmp.Or(failureLabel(failure, false), "The provider failed")+". Trying a fallback model.")
	r.noteTrigger(apiErr, route.APIKey)
	if !a.failover(ctx, r, settings, route, failure, reason) {
		return unrecovered
	}
	r.restart()
	// Limit fallback restarts per step to APIMaxRetries.
	limit := settings.GetInt(agentconfig.APIMaxRetries)
	if th := turningOf(ctx); th != nil && !th.restarts.again(limit) {
		th.exit = agentfailure.ExitRebuilt
		log.Warn().Str("session", r.sessionID()).Int("limit", limit).
			Msg("Turn exceeded fallback retry limit, so it ends")
		return unrecovered
	}
	return retried
}

// unfit marks the turn as window-exhausted and returns an exhaustedWindow error.
func unfit(ctx context.Context, exit, reply string) (recovery, string, error) {
	if th := turningOf(ctx); th != nil {
		th.exit = exit
	}
	return ended, "", &exhaustedWindow{text: reply}
}

// spend increments compression attempts and returns an exhaustion reply when the limit is reached.
func (a *Agent) spend(r *run, settings *config.Config, tooLarge bool, model string) (string, bool) {
	limit := max(settings.GetInt(contextsconfig.MaxAttempts), 1)
	r.mu.Lock()
	r.cx.attempts++
	attempts := r.cx.attempts
	r.mu.Unlock()
	if attempts <= limit {
		return "", false
	}
	if tooLarge {
		a.warn(r, fmt.Sprintf("Summarizing was tried %s and the request is still too large to send.\n%s", strs.Count(limit, "time"), overflowRetryHint))
		log.Error().Msgf("413 compression failed after %d attempts.", limit)
		return agentfailure.Site(agentfailure.TooLarge, agentfailure.Fields{Model: model}), true
	}
	a.warn(r, fmt.Sprintf("Summarizing was tried %s and the session still does not fit the model.\n%s", strs.Count(limit, "time"), overflowRetryHint))
	log.Error().Msgf("Context compression failed after %d attempts.", limit)
	return agentfailure.Site(agentfailure.Overflow, agentfailure.Fields{Model: model}), true
}

// squeeze compresses history immediately during overflow recovery.
func (a *Agent) squeeze(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int,
	overflow string, failOnTimeout bool) (compressed, string, error) {
	done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "overflow", tokens: tokens, bypass: true, overflow: overflow})
	if err != nil {
		return done, "", err
	}
	if !done.stored {
		if reply, deferred := a.deferredReply(r); deferred {
			r.mu.Lock()
			r.cx.attempts--
			r.mu.Unlock()
			return done, reply, nil
		}
	}
	r.mu.Lock()
	timedOut := r.cx.timedOut
	r.mu.Unlock()
	if failOnTimeout && timedOut {
		// Retrying the identical request would fail again.
		_, _, err := unfit(ctx, agentfailure.ExitCompressionTimeout, compressionTimeoutReply)
		return done, "", err
	}
	return done, "", nil
}

// deferredReply returns a wait notice when compression was deferred by a lock or transient block.
func (a *Agent) deferredReply(r *run) (string, bool) {
	r.mu.Lock()
	deferred := r.cx.deferred
	r.mu.Unlock()
	switch {
	case strings.HasPrefix(deferred, "lock:"):
		log.Info().Msgf("turn deferred: compression lock held by another path (session=%s holder=%s), not counting as compression "+
			"exhaustion", r.sessionID(), strings.TrimPrefix(deferred, "lock:"))
		return lockedReply, true
	case strings.HasPrefix(deferred, "transient:"):
		log.Info().Msgf("turn deferred: compression transiently blocked (%s) (session=%s), not counting as compression exhaustion",
			strings.TrimPrefix(deferred, "transient:"), r.sessionID())
		return transientReply, true
	}
	return "", false
}

// recoverTooLarge handles payload-too-large (413) errors by compressing history or stripping tool images.
func (a *Agent) recoverTooLarge(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine,
	request []*sessionsv1.Message, tokens int, model, overflow string) (recovery, string, error) {
	if reply, spent := a.spend(r, settings, true, model); spent {
		return unfit(ctx, agentfailure.ExitCompressionSpent, reply)
	}
	r.mu.Lock()
	attempts := r.cx.attempts
	r.mu.Unlock()
	a.tell(r, fmt.Sprintf("The request was too large for the provider. Summarizing older messages, try %d of %d.", attempts,
		max(settings.GetInt(contextsconfig.MaxAttempts), 1)))
	before := payloadBytes(request)
	done, reply, err := a.squeeze(ctx, r, settings, env, engine, tokens, overflow, false)
	if err != nil || reply != "" {
		return ended, reply, err
	}
	after := payloadBytes(done.after)
	if done.stored && (len(done.after) < len(done.before) || after > 0 && float64(after) < float64(before)*0.95) {
		if len(done.after) < len(done.before) {
			a.tell(r, retryMessagesStatus(len(done.before), len(done.after)))
		} else {
			a.tell(r, fmt.Sprintf("Shrank the request from %s to %s. Trying again.", strs.Size(float64(before)), strs.Size(float64(after))))
		}
		pause(ctx, recoveryPause)
		return retried, "", nil
	}
	r.mu.Lock()
	stripped := r.cx.stripTools
	r.cx.stripTools = true
	r.mu.Unlock()
	if !stripped && toolImages(request) {
		a.tell(r, "Summarizing could not shrink the request further, so images from tool results are left out. Trying again.")
		return retried, "", nil
	}
	a.warn(r, "The request is too large to send and can't be made smaller.\n"+overflowRetryHint)
	log.Error().Msg("413 payload too large. Cannot compress further.")
	return unfit(ctx, agentfailure.ExitCompressionSpent, agentfailure.Site(agentfailure.TooLarge, agentfailure.Fields{Model: model}))
}

// recoverLength handles context-length refusals by clamping output caps, updating window limits, or compressing history.
func (a *Agent) recoverLength(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, message string,
	request []*sessionsv1.Message, tokens int, model, overflow string) (recovery, string, error) {
	window := env.Window
	if room, ok := models.OutputBudget(message); ok {
		local := window - tokens
		safe := max(1, room-64)
		if local > 0 {
			safe = max(1, min(room, local)-64)
		}
		r.mu.Lock()
		r.cx.outputCap = safe
		r.mu.Unlock()
		a.tell(r, fmt.Sprintf("The provider has room for only %s output tokens alongside %s input tokens, so replies are capped at %s tokens. "+
			"Trying again.", strs.Thousands(room), strs.Thousands(tokens), strs.Thousands(safe)))
		if reply, spent := a.spend(r, settings, false, model); spent {
			return unfit(ctx, agentfailure.ExitCompressionSpent, reply)
		}
		if _, reply, err := a.squeeze(ctx, r, settings, env, engine, tokens, overflow, false); err != nil {
			if ctx.Err() != nil {
				return ended, "", err
			}
			log.Warn().Err(err).Msg("Output-cap compression hit an error, retrying on max_tokens only.")
		} else if reply != "" {
			return ended, reply, nil
		}
		return retried, "", nil
	}
	if models.OutputCapError(message) {
		// Cap future requests at the model's published maximum output if available.
		if most := a.facts(ctx, settings, env.Route).MaxOutput; most > 0 {
			r.mu.Lock()
			clamped := r.cx.outputCap == 0 || r.cx.outputCap > most
			if clamped {
				r.cx.outputCap = most
			}
			r.mu.Unlock()
			if clamped {
				a.tell(r, fmt.Sprintf("The provider refused the requested reply length, so replies are capped at the model's published output limit "+
					"of %s tokens. Trying again.", strs.Thousands(most)))
				return retried, "", nil
			}
		}
		hint := "Check the output token limit set for the model on its server or proxy."
		if env.Route.Mode == provider.ModeAnthropicMessages {
			hint = "Lower Max output with /settings max output."
		}
		a.warn(r, "The provider refused the reply length asked for as more than it allows for this model, and did not say how much it allows. "+
			"Summarizing can't fix this, because the limit is on the reply.\n"+hint)
		log.Error().Msg("Output-cap error not routed into compression (max_tokens over provider cap): " + strs.Head(message, 200))
		return ended, "The provider refused the reply length asked for as more than it allows for this model, and did not say how much it allows.", nil
	}
	adopted := 0
	if lower, ok := models.LowerContextLimit(message, window); ok {
		a.tell(r, fmt.Sprintf("The provider reports a context window of %s tokens instead of %s, so the assumed size is updated.",
			strs.Thousands(lower), strs.Thousands(window)))
		// Apply the lower window immediately. confirmWindow persists it after a successful reply.
		r.mu.Lock()
		r.boundTo(env.Route)
		r.cx.probed = lower
		r.mu.Unlock()
		adopted, env.Window = lower, lower
		engine.Bind(env)
	} else if quoted, ok := models.ContextLimit(message); ok {
		a.tell(r, fmt.Sprintf("The provider reports a context limit of %s tokens, which is not below the assumed %s.",
			strs.Thousands(quoted), strs.Thousands(window)))
	} else {
		a.tell(r, fmt.Sprintf("The request exceeded the model's context limit without a reported size, so the assumed %s tokens are kept.",
			strs.Thousands(window)))
	}
	// Include reserved output tokens in the total server request size check.
	asked := tokens + max(0, r.outputCap(env.Reserve))
	if models.Local(env.Route.BaseURL) && !quotedCount().MatchString(message) && env.Window > 0 && float64(asked) < float64(env.Window)*unexplainedShare {
		a.warn(r, fmt.Sprintf("The model server refused the request as too large, though it only uses about %s out of %s tokens, so the session is "+
			"not summarized.", strs.Thousands(asked), strs.Thousands(env.Window)))
		log.Error().Msgf("Provider context rejection not explained by request size (~%s of %s tokens), skipping compression: %s",
			strs.Thousands(asked), strs.Thousands(env.Window), strs.Head(message, 200))
		// Clear cached window so the next turn re-probes the server.
		if host := a.models.Host(); host != nil {
			host.ForgetWindow(settings, env.Route)
		}
		return ended, agentfailure.Site(agentfailure.ServerRejected, agentfailure.Fields{Model: model, Tokens: asked, Window: env.Window}), nil
	}
	if reply, spent := a.spend(r, settings, false, model); spent {
		return unfit(ctx, agentfailure.ExitCompressionSpent, reply)
	}
	r.mu.Lock()
	attempts := r.cx.attempts
	r.mu.Unlock()
	a.tell(r, retryTooLargeStatus(tokens, attempts, max(settings.GetInt(contextsconfig.MaxAttempts), 1)))
	done, reply, err := a.squeeze(ctx, r, settings, env, engine, tokens, overflow, true)
	if err != nil || reply != "" {
		return ended, reply, err
	}
	p := r.pricing()
	after := requestTokens(p, nil, done.after, nil)
	before := requestTokens(p, nil, done.before, nil)
	if done.stored && shrank(len(done.before), len(done.after), before, after) {
		if len(done.after) < len(done.before) {
			a.tell(r, retryMessagesStatus(len(done.before), len(done.after)))
		} else {
			a.tell(r, retryTokensStatus(before, after))
		}
	}
	if done.stored && shrank(len(done.before), len(done.after), before, after) || adopted > 0 && adopted < window {
		pause(ctx, recoveryPause)
		r.mu.Lock()
		r.cx.overflow = true
		r.mu.Unlock()
		return retried, "", nil
	}
	a.warn(r, fmt.Sprintf("The session, at about %s tokens, is too long for the model and can't be made smaller.\n%s", strs.Thousands(after),
		overflowRetryHint))
	log.Error().Msgf("Context length exceeded: %s tokens. Cannot compress further.", strs.Thousands(after))
	return unfit(ctx, agentfailure.ExitCompressionSpent, agentfailure.Site(agentfailure.Overflow, agentfailure.Fields{Model: model}))
}

// payloadBytes estimates the serialized size of messages including text, reasoning, tool calls, media, and carriers.
func payloadBytes(messages []*sessionsv1.Message) int {
	total := 0
	for _, m := range messages {
		total += len(contexts.Text(m)) + len(m.GetReasoning()) + len(m.GetToolCallId())
		for _, call := range m.GetToolCalls() {
			total += len(call.GetArguments()) + len(call.GetName()) + len(call.GetId())
		}
		for _, media := range m.GetMedia() {
			total += base64.StdEncoding.EncodedLen(len(media.GetData())) + len(media.GetMimeType())
		}
		for _, kept := range m.GetCarriers() {
			total += len(kept)
		}
	}
	return total
}

// toolImages reports whether any tool result message includes images.
func toolImages(messages []*sessionsv1.Message) bool {
	for _, m := range messages {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL && len(m.GetMedia()) > 0 {
			return true
		}
	}
	return false
}

// withoutToolImages strips images from tool results so oversized requests can retry.
func withoutToolImages(messages []*sessionsv1.Message) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, len(messages))
	for i, m := range messages {
		out[i] = m
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL && len(m.GetMedia()) > 0 {
			copied := contexts.Copy(m)
			copied.Media = nil
			copied.Text = strings.TrimSpace(copied.GetText() + "\n[screenshot removed to fit the request]")
			out[i] = copied
		}
	}
	return out
}

// toolImageMarkers and imageSizeMarkers classify provider errors about unsupported tool images vs oversized images.
var (
	toolImageMarkers = []string{"tool", "not supported", "unsupported", "only text", "must be a string", "expected a string", "invalid content",
		"not allowed"}
	imageSizeMarkers = []string{"too large", "too big", "exceeds", "maximum size", "dimensions"}
)

// toolImagesRefused reports whether err indicates the provider rejects images inside tool results.
func toolImagesRefused(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok {
		return false
	}
	if failure.Reason == provider.ReasonToolMedia {
		return true
	}
	if failure.StatusCode != 400 && failure.Kind != provider.ErrInvalidRequest {
		return false
	}
	text := strings.ToLower(failure.Message)
	if !strings.Contains(text, "image") || slices.ContainsFunc(imageSizeMarkers, func(marker string) bool { return strings.Contains(text, marker) }) {
		return false
	}
	return slices.ContainsFunc(toolImageMarkers, func(marker string) bool { return strings.Contains(text, marker) })
}

// refuseToolImages records that the model rejects tool-result images and strips them from the current request.
func (a *Agent) refuseToolImages(r *run, aux *auxiliary.Client, route provider.Route, err error, request []*sessionsv1.Message) bool {
	if !toolImages(request) || !toolImagesRefused(err) {
		return false
	}
	if aux != nil {
		aux.RefusedToolImages(route)
	}
	r.mu.Lock()
	stripped := r.cx.stripTools
	r.cx.stripTools = true
	r.mu.Unlock()
	if stripped {
		return false
	}
	a.tell(r, "The provider does not accept images in tool results for this model, so they are omitted from this request and described in later "+
		"requests. Trying again.")
	return true
}

func pause(ctx context.Context, wait time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(wait):
	}
}

// checkpointSuppressed logs once when CheckpointRequired disables provider-native compaction.
var checkpointSuppressed sync.Once

// nativeCompaction returns the provider compaction configuration when enabled and compatible with checkpoint settings.
func nativeCompaction(settings *config.Config, route provider.Route, facts provider.Facts) []map[string]any {
	if route.Mode != provider.ModeCodexResponses || facts.Compacts != provider.Yes || !settings.GetBool(contextsconfig.CodexNative) ||
		!settings.GetBool(contextsconfig.Enabled) {
		return nil
	}
	if settings.GetBool(contextsconfig.CheckpointRequired) {
		checkpointSuppressed.Do(func() {
			log.Warn().Msgf("%s is enabled, so provider-native compaction (%s) is disabled to preserve icebath checkpoints.",
				contextsconfig.CheckpointRequired, nativeField)
		})
		return nil
	}
	if !facts.Sends(nativeField) {
		return nil
	}
	return []map[string]any{{"type": "compaction", "compact_threshold": settings.GetInt(contextsconfig.CodexCompactThreshold)}}
}

// below returns a threshold with headroom below limit, or 0 if limit is unknown.
func below(limit int) int {
	switch {
	case limit <= 0:
		return 0
	case limit > nativeMargin:
		return max(1024, limit-nativeMargin)
	}
	return max(1024, int(float64(limit)*nativeShare))
}

// nativeThreshold returns the compaction threshold capped below the local trigger.
func nativeThreshold(set, trigger, fallback int) int {
	upper := below(trigger)
	switch {
	case set <= 0 && upper > 0:
		return upper
	case set <= 0:
		return fallback
	case upper == 0:
		return set
	}
	return max(1024, min(set, upper))
}

// nativeFields returns provider compaction parameters when enabled for the current run and route.
func (a *Agent) nativeFields(r *run, settings *config.Config, route provider.Route, engine contexts.Engine) map[string]any {
	r.mu.Lock()
	off := r.cx.nativeOff
	r.mu.Unlock()
	if off {
		return nil
	}
	facts := a.facts(a.ctx, settings, route)
	management := nativeCompaction(settings, route, facts)
	if management == nil {
		return nil
	}
	trigger := 0
	if engine != nil {
		trigger = engine.Status().Threshold
	}
	fallback := facts.CompactAt
	if fallback <= 0 {
		fallback = below(a.window(a.ctx, settings, route))
	}
	management[0]["compact_threshold"] = nativeThreshold(settings.GetInt(contextsconfig.CodexCompactThreshold), trigger, fallback)
	return map[string]any{nativeField: management}
}

// nativeRejected reports whether err indicates the provider rejected the context_management field.
func nativeRejected(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.StatusCode != 0 && failure.StatusCode != 400 {
		return false
	}
	text := strings.ToLower(failure.Message)
	if !strings.Contains(text, "context_management") && !strings.Contains(text, "compact_threshold") {
		return false
	}
	for _, marker := range []string{"unknown", "unsupported", "invalid", "unexpected", "not permitted", "not allowed", "unrecognized", "extra field",
		"no such", "bad request", "not supported"} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// outgrownTold is added to the failure of a reply that outgrew the model after its message was left out of the session.
const outgrownTold = "That message was left out of the conversation, so the session does not grow past what the model takes."

// inputSaid lists refusal phrases that say outright that the input is too long, whatever output budget the same text quotes.
var inputSaid = []string{"prompt is too long", "input is too long"}

// outgrewWindow reports whether a failed reply ended because the session no longer fits the model: summarizing ran out of tries or
// time, summarizing is off while the provider refused the size, or the provider's size refusal outlasted every recovery. A refusal of
// the reply length alone is not one, so that message stays in the session, and neither is a refusal compressing cannot fix, such as
// a content policy block or a rate limit.
func outgrewWindow(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, contexts.ErrExhausted) {
		return true
	}
	if _, ok := errors.AsType[*unshortened](err); ok {
		return true
	}
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || !agentfailure.ReasonOf(failure).Pressure() {
		return false
	}
	lower := strings.ToLower(failure.Message)
	return !outputRefusal(failure.Message) || slices.ContainsFunc(inputSaid, func(phrase string) bool { return strings.Contains(lower, phrase) })
}
