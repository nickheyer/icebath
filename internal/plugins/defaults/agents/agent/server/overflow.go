package server

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Share of the known window below which a local server's refusal of the size is not explained by the request
	unexplainedShare = 0.5
	// Native compaction: the room left under the local trigger, and the compact threshold's share of a limit that is not above that room
	nativeMargin = 8192
	nativeShare  = 0.8
	// Pause before a request compressed after a refusal goes again
	recoveryPause = 2 * time.Second
)

// nativeField is the request field that asks the provider to compact the session's messages itself. When the provider refuses this field,
// the refusal is learned for the model under this name.
const nativeField = "context_management"

// Four or more digits in a row, which a refusal quoting the request's size carries
var quotedCount = regexp.MustCompile(`\p{Nd}{4,}`)

// What a turn does after a provider refused its request
type recovery int

const (
	// The refusal is of something else, for the rest of the turn to handle
	unrecovered recovery = iota
	// The request was made smaller, so it is sent again
	retried
	// The turn ends with the reply given
	ended
)

// Recovers a turn from a provider's refusal of its request for its size: the output cap clamped to the room the provider states, the
// window the provider names adopted, the session compressed, the pictures shrunk. The reply the turn ends with when nothing helps, a
// fallback model for a refusal nothing mends, and an error wrapping contexts.ErrExhausted for a session that can no longer fit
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
		// The refusal is kept for the model, so no later request on it asks again: the field is refused and the provider no longer counts
		// as one that compacts the model's conversations
		a.learn(settings, env.Route, func(learned *provider.Facts) {
			learned.Refuse(nativeField, provider.RemedyDrop)
			learned.Compacts = provider.No
		})
		if !off {
			a.tell(r, "The provider does not summarize sessions on this model itself, so icebath summarizes them. Trying again.")
			return retried, "", nil
		}
	}
	model := env.Route.Model
	if wrapped(apiErr) {
		return a.recoverLength(ctx, r, settings, env, engine, message, request, tokens, model, overflowReason(failure, provider.ReasonContextOverflow))
	}
	// With summarizing off nothing shrinks the session, though a refusal of the reply's length is still mended by the output cap
	if pressure(refusal) && !settings.GetBool(contextsconfig.Enabled) && !outputRefusal(message) {
		a.tell(r, "⚠ The session is too long for the model, and Shorten long sessions is off, so it is not summarized.\nType /compress to summarize "+
			"it now, /new to start a new session, pick a model with a bigger context window, or remove attachments.")
		log.Error().Str("session", r.sessionID()).Str("refusal", string(refusal)).
			Msg("The provider refused the request for its size while automatic summarizing is off, so nothing is summarized")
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
				a.tell(r, "An image was larger than the provider takes, so icebath shrank the images. Trying again.")
				return retried, "", nil
			}
			log.Info().Str("session", r.sessionID()).
				Msg("Image-shrink recovery: no image of the request shrank, so the refusal goes on to the fallback models")
		}
		// No shrink is left to make, so the request would go again as it was refused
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

// A turn ended on a refusal of its size while summarizing is off: the words the user is told, which unwrap to the provider's refusal, so the
// turn fails for the context overflow it is, which no retry of the same request mends
type unshortened struct {
	text    string
	failure *provider.APIError
}

func (e *unshortened) Error() string { return e.text }

func (e *unshortened) Unwrap() error { return e.failure }

// Whether the refusal is of the request's size, which a compressed session mends
func pressure(refusal contexts.Refusal) bool {
	return refusal == contexts.Overflow || refusal == contexts.TooLarge || refusal == contexts.LongTier
}

// Whether the provider's words refuse the reply's length rather than the session's size
func outputRefusal(message string) bool {
	_, stated := models.OutputBudget(message)
	return stated || models.OutputCapError(message)
}

// Window the long-context tier holds a session to when no price of the model states where its long-context prices start
const tierWindow = 200_000

// Recovery from a request the account's tier does not cover without extra usage, a limit of the account never learned for the model
// (upstream _cap_long_context_tier)
func (a *Agent) recoverTier(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, failure error,
	request []*sessionsv1.Message, tokens int) (recovery, string, error) {
	limit := tierWindow
	if price := a.facts(ctx, settings, env.Route).Price; price != nil {
		if threshold := price.At(time.Now()).Threshold; threshold > 0 {
			limit = threshold
		}
	}
	// A window no source states is bounded by the tier as well, so the next request is weighed against it
	old := env.Window
	capped := old <= 0 || old > limit
	if capped {
		r.mu.Lock()
		r.boundTo(env.Route)
		r.cx.tierCap = limit
		r.mu.Unlock()
		env.Window = limit
		engine.Bind(env)
		log.Warn().Str("session", r.sessionID()).Int("from", old).Int("to", limit).
			Msg("The account's long-context tier needs extra usage, so the session's window comes down to the tier")
	}
	r.mu.Lock()
	r.cx.attempts++
	attempts := r.cx.attempts
	r.mu.Unlock()
	if attempts > max(settings.GetInt(contextsconfig.MaxAttempts), 1) {
		log.Warn().Str("session", r.sessionID()).Msg("The long-context tier refused the request after every compression of the turn")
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
			a.tell(r, fmt.Sprintf("The account's tier does not cover requests this long without extra usage, so the session is held to %s tokens, "+
				"down from %s. Trying again.", strs.Thousands(limit), strs.Thousands(old)))
		case capped:
			a.tell(r, fmt.Sprintf("The account's tier does not cover requests this long without extra usage, so the session is held to %s tokens. "+
				"Trying again.", strs.Thousands(limit)))
		default:
			a.tell(r, retryMessagesStatus(len(done.before), len(done.after)))
		}
		pause(ctx, recoveryPause)
		// The provider proved the request does not fit, so the next one is weighed before it goes
		r.mu.Lock()
		r.cx.overflow = true
		r.mu.Unlock()
		return retried, "", nil
	}
	log.Warn().Str("session", r.sessionID()).Int("messages", len(request)).Int("tokens", tokens).
		Msg("Holding the session to the long-context tier made no room, so the refusal goes on to the fallback models")
	return a.fallBack(ctx, r, settings, env.Route, failure, "the account's tier does not cover requests this long"), "", nil
}

// Moves the session to its next fallback model for a refusal no change of the request mends, unrecovered when none takes the step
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
	// The step starts again on a fallback model only so often since the model last answered, then the turn ends with the refusal
	limit := settings.GetInt(agentconfig.APIMaxRetries)
	if th := turningOf(ctx); th != nil && !th.restarts.again(limit) {
		th.exit = agentfailure.ExitRebuilt
		log.Warn().Str("session", r.sessionID()).Int("limit", limit).
			Msg("The turn started its step again on a fallback model more times than its retries allow, so it ends")
		return unrecovered
	}
	return retried
}

// The end of a turn whose session can no longer fit the model, which sends the chat's later messages to a new session. The turn keeps
// exit as why it ended: its compression timed out or its compressions were spent (agentfailure.ExitCompressionTimeout,
// agentfailure.ExitCompressionSpent)
func unfit(ctx context.Context, exit, reply string) (recovery, string, error) {
	if th := turningOf(ctx); th != nil {
		th.exit = exit
	}
	return ended, "", &exhaustedWindow{text: reply}
}

// Counts one compression against the turn's attempts. The reply the turn ends with once they are spent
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
		a.tell(r, fmt.Sprintf("⚠ Summarizing was tried %s and the request is still too large to send.\n%s", strs.Count(limit, "time"), overflowRetryHint))
		log.Error().Msgf("413 compression failed after %d attempts.", limit)
		return agentfailure.Site(agentfailure.TooLarge, agentfailure.Fields{Model: model}), true
	}
	a.tell(r, fmt.Sprintf("⚠ Summarizing was tried %s and the session still does not fit the model.\n%s", strs.Count(limit, "time"), overflowRetryHint))
	log.Error().Msgf("Context compression failed after %d attempts.", limit)
	return agentfailure.Site(agentfailure.Overflow, agentfailure.Fields{Model: model}), true
}

// One compression of a refused request that waits for no cooldown. The reply the turn ends with when the compression was held off for a
// moment or timed out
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
		// Sending the request again would meet the same refusal, so the session no longer fits the model
		_, _, err := unfit(ctx, agentfailure.ExitCompressionTimeout, compressionTimeoutReply)
		return done, "", err
	}
	return done, "", nil
}

// Reply of a turn whose compression was held off for a moment, by another compression of the session or a cooldown, which does not count
// as running out of attempts. false when none was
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

// Recovery from a body too large for the provider, the progress of the compression weighed in bytes. overflow is why the provider refused
// it, as the compression's record names it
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
	a.tell(r, "⚠ The request is too large to send and can't be made smaller.\n"+overflowRetryHint)
	log.Error().Msg("413 payload too large. Cannot compress further.")
	return unfit(ctx, agentfailure.ExitCompressionSpent, agentfailure.Site(agentfailure.TooLarge, agentfailure.Fields{Model: model}))
}

// Recovery from a request over the window: the output cap clamped when the provider states the room left, the window it names adopted,
// then the session compressed. overflow is why the provider refused it, as the compression's record names it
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
		a.tell(r, fmt.Sprintf("The provider has room for only %s tokens of reply beside the session's about %s, so replies are held to %s tokens. "+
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
		// A limit the model's listing or the models.dev registry publishes is what the next request asks for, once
		if most := a.facts(ctx, settings, env.Route).MaxOutput; most > 0 {
			r.mu.Lock()
			clamped := r.cx.outputCap == 0 || r.cx.outputCap > most
			if clamped {
				r.cx.outputCap = most
			}
			r.mu.Unlock()
			if clamped {
				a.tell(r, fmt.Sprintf("The provider refused the reply length asked for, so replies are held to the model's published output limit "+
					"of %s tokens. Trying again.", strs.Thousands(most)))
				return retried, "", nil
			}
		}
		hint := "Check the output token limit set for the model on its server or proxy."
		if env.Route.Mode == provider.ModeAnthropicMessages {
			hint = "Lower Max output with /settings max output."
		}
		a.tell(r, "⚠ The provider refused the reply length asked for as more than it allows for this model, and did not say how much it allows. "+
			"Summarizing can't fix this, because the limit is on the reply.\n"+hint)
		log.Error().Msg("Output-cap error not routed into compression (max_tokens over provider cap): " + strs.Head(message, 200))
		return ended, "The provider refused the reply length asked for as more than it allows for this model, and did not say how much it allows.", nil
	}
	adopted := 0
	if lower, ok := models.LowerContextLimit(message, window); ok {
		a.tell(r, fmt.Sprintf("The provider reports a context window of %s tokens, not %s, so icebath now uses the reported size.", strs.Thousands(lower),
			strs.Thousands(window)))
		// The run holds the window found at once, and it is kept for the model once a reply came back under it (confirmWindow)
		r.mu.Lock()
		r.boundTo(env.Route)
		r.cx.probed = lower
		r.mu.Unlock()
		adopted, env.Window = lower, lower
		engine.Bind(env)
	} else if quoted, ok := models.ContextLimit(message); ok {
		a.tell(r, fmt.Sprintf("The provider says the model reads at most %s tokens, which is not below the %s icebath assumed, so that stays.",
			strs.Thousands(quoted), strs.Thousands(window)))
	} else {
		a.tell(r, fmt.Sprintf("The request was more than the model can read, and the provider did not say how much it reads, so icebath keeps "+
			"assuming %s tokens.", strs.Thousands(window)))
	}
	// The request as the server weighs it holds the room asked for the reply as well
	asked := tokens + max(0, r.outputCap(env.Reserve))
	if models.Local(env.Route.BaseURL) && !quotedCount.MatchString(message) && env.Window > 0 && float64(asked) < float64(env.Window)*unexplainedShare {
		a.tell(r, fmt.Sprintf("⚠ The model server refused the request as too large, though it only uses about %s out of %s tokens, so the session is "+
			"not summarized.", strs.Thousands(asked), strs.Thousands(env.Window)))
		log.Error().Msgf("Provider context rejection not explained by request size (~%s of %s tokens), skipping compression: %s",
			strs.Thousands(asked), strs.Thousands(env.Window), strs.Head(message, 200))
		// The server may run the model with a smaller window than the one kept for it, so the next turn asks it again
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
	a.tell(r, fmt.Sprintf("⚠ The session, at about %s tokens, is too long for the model and can't be made smaller.\n%s", strs.Thousands(after),
		overflowRetryHint))
	log.Error().Msgf("Context length exceeded: %s tokens. Cannot compress further.", strs.Thousands(after))
	return unfit(ctx, agentfailure.ExitCompressionSpent, agentfailure.Site(agentfailure.Overflow, agentfailure.Fields{Model: model}))
}

// Bytes of the messages as they are sent: their text, reasoning, calls and the ids that pair them, each picture and video as the base64 a
// body carries, and every part a reply keeps to replay, such as encrypted reasoning and signatures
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

// Whether tool results of the messages carry pictures
func toolImages(messages []*sessionsv1.Message) bool {
	for _, m := range messages {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL && len(m.GetMedia()) > 0 {
			return true
		}
	}
	return false
}

// Messages with the pictures of tool results taken out, for a request that stays too large with them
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

// toolImageMarkers are the words that mark a provider's tool image refusal, beside a word for images. imageSizeMarkers mark a refusal for
// an oversized image, which recover shrinks instead.
var (
	toolImageMarkers = []string{"tool", "not supported", "unsupported", "only text", "must be a string", "expected a string", "invalid content",
		"not allowed"}
	imageSizeMarkers = []string{"too large", "too big", "exceeds", "maximum size", "dimensions"}
)

// toolImagesRefused reports whether the failure is the provider refusing images inside tool results: one the classifier read so, or a
// refused request with a message about an image and about tool content or an unsupported part, and not about image size.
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

// refuseToolImages learns the provider's refusal of images inside tool results for the route's model, and the request goes again with the
// tool images left out. Every later request on the model gets the tool images as descriptions. It is false when the failure is not such a
// refusal, when the request did not include tool images, and when this turn already left them out.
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
	a.tell(r, "The provider does not accept images in tool results for this model, so they are left out of this request and described in later "+
		"requests. Trying again.")
	return true
}

func pause(ctx context.Context, wait time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(wait):
	}
}

// Warns once in the process that a required checkpoint holds the provider's own compaction off
var checkpointSuppressed sync.Once

// The context_management field that asks the provider to compact the session's messages itself, nil when the route does not take it or the
// settings do not ask for it. A Responses route asks it of a provider whose facts say it compacts a conversation itself (provider.Facts
// Compacts, which its kind or the profile states and a refusal turns off for the model), and of no other. Summaries that require a
// checkpoint keep it off, as the provider's compaction has no checkpoint before it, which is warned of once
func nativeCompaction(settings *config.Config, route provider.Route, facts provider.Facts) []map[string]any {
	if route.Mode != provider.ModeCodexResponses || facts.Compacts != provider.Yes || !settings.GetBool(contextsconfig.CodexNative) ||
		!settings.GetBool(contextsconfig.Enabled) {
		return nil
	}
	if settings.GetBool(contextsconfig.CheckpointRequired) {
		checkpointSuppressed.Do(func() {
			log.Warn().Msgf("%s is on, so the provider's own compaction of a session (%s) is off and icebath's summaries, which save a "+
				"checkpoint first, stay in charge.", contextsconfig.CheckpointRequired, nativeField)
		})
		return nil
	}
	if !facts.Sends(nativeField) {
		return nil
	}
	return []map[string]any{{"type": "compaction", "compact_threshold": settings.GetInt(contextsconfig.CodexCompactThreshold)}}
}

// below returns a threshold held under the limit with room to spare: the margin under it, or a share of it for a limit no larger than the
// margin. It is 0 when the limit is not known.
func below(limit int) int {
	switch {
	case limit <= 0:
		return 0
	case limit > nativeMargin:
		return max(1024, limit-nativeMargin)
	}
	return max(1024, int(float64(limit)*nativeShare))
}

// The compact threshold of native compaction: the one set, held under the local trigger with room to spare. The room under the trigger
// when none is set, and the fallback when no trigger is known either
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

// nativeFields returns the request fields that ask the provider to compact the session's messages itself. It is nil when the provider
// should not compact them. When the settings leave the threshold empty and the local trigger is unknown, the threshold is the provider's stated
// compaction point for the model, otherwise the room under the model's window.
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

// Whether the provider refused the request for its context_management field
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
