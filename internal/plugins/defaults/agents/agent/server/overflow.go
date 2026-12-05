package server

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/models"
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
// window the provider names adopted, the session compressed, the pictures shrunk. The reply the turn ends with when nothing helps
func (a *Agent) recover(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, failure error,
	request []*sessionsv1.Message, tokens int) (recovery, string, error) {
	refusal := contexts.Refused(failure, contexts.Load{Tokens: tokens, Window: env.Window, Messages: len(request)})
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
		// The refusal is kept for the model, so no later request on it asks again
		a.learn(settings, env.Route, func(learned *provider.Facts) { learned.Refuse(nativeField, provider.RemedyDrop) })
		if !off {
			a.tell(r, "The provider does not summarize sessions on this model itself, so icebath summarizes them. Trying again.")
			return retried, "", nil
		}
	}
	model := env.Route.Model
	switch refusal {
	case contexts.ImageTooLarge:
		r.mu.Lock()
		first := r.cx.shrink == 0
		if first {
			r.cx.shrink = contexts.ImageLimit(message)
		}
		r.mu.Unlock()
		if _, changed := contexts.ShrinkImages(request, contexts.ImageLimit(message)); first && changed {
			a.tell(r, "An image was larger than the provider takes, so icebath shrank the images. Trying again.")
			return retried, "", nil
		}
		r.mu.Lock()
		r.cx.shrink = 0
		r.mu.Unlock()
		log.Info().Msg("image-shrink recovery: no data-URL image parts found or shrink didn't reduce size, surfacing original error.")
		return unrecovered, "", nil
	case contexts.TooLarge:
		return a.recoverTooLarge(ctx, r, settings, env, engine, request, tokens, model)
	case contexts.Overflow, contexts.LongTier:
		return a.recoverLength(ctx, r, settings, env, engine, message, request, tokens, model, refusal)
	}
	return unrecovered, "", nil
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
		return fmt.Sprintf(tooLargeCopy, model), true
	}
	a.tell(r, fmt.Sprintf("⚠ Summarizing was tried %s and the session still does not fit the model.\n%s", strs.Count(limit, "time"), overflowRetryHint))
	log.Error().Msgf("Context compression failed after %d attempts.", limit)
	return fmt.Sprintf(overflowCopy, model), true
}

// One compression of a refused request that waits for no cooldown. The reply the turn ends with when the compression was held off for a
// moment or timed out
func (a *Agent) squeeze(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int,
	failOnTimeout bool) (compressed, string, error) {
	done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "overflow", tokens: tokens, bypass: true})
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
		return done, compressionTimeoutReply, nil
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

// Recovery from a body too large for the provider, the progress of the compression weighed in bytes
func (a *Agent) recoverTooLarge(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine,
	request []*sessionsv1.Message, tokens int, model string) (recovery, string, error) {
	if reply, spent := a.spend(r, settings, true, model); spent {
		return ended, reply, nil
	}
	r.mu.Lock()
	attempts := r.cx.attempts
	r.mu.Unlock()
	a.tell(r, fmt.Sprintf("The request was too large for the provider. Summarizing older messages, try %d of %d.", attempts,
		max(settings.GetInt(contextsconfig.MaxAttempts), 1)))
	before := payloadBytes(request)
	done, reply, err := a.squeeze(ctx, r, settings, env, engine, tokens, false)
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
	return ended, fmt.Sprintf(tooLargeCopy, model), nil
}

// Recovery from a request over the window: the output cap clamped when the provider states the room left, the window it names adopted,
// then the session compressed
func (a *Agent) recoverLength(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, message string,
	request []*sessionsv1.Message, tokens int, model string, refusal contexts.Refusal) (recovery, string, error) {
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
			return ended, reply, nil
		}
		if _, reply, err := a.squeeze(ctx, r, settings, env, engine, tokens, false); err != nil {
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
	if lower, ok := models.LowerContextLimit(message, window); ok && refusal == contexts.Overflow {
		a.tell(r, fmt.Sprintf("The provider reports a context window of %s tokens, not %s, so icebath now uses the reported size.", strs.Thousands(lower),
			strs.Thousands(window)))
		if host := a.models.Host(); host != nil {
			host.LearnWindow(settings, env.Route, lower)
		}
		adopted, env.Window = lower, lower
		engine.Bind(env)
	} else if quoted, ok := models.ContextLimit(message); ok {
		a.tell(r, fmt.Sprintf("The provider says the model reads at most %s tokens, which is not below the %s icebath assumed, so that stays.",
			strs.Thousands(quoted), strs.Thousands(window)))
	} else {
		a.tell(r, fmt.Sprintf("The request was more than the model can read, and the provider did not say how much it reads, so icebath keeps "+
			"assuming %s tokens.", strs.Thousands(window)))
	}
	if models.Local(env.Route.BaseURL) && !quotedCount.MatchString(message) && env.Window > 0 && float64(tokens) < float64(env.Window)*unexplainedShare {
		a.tell(r, fmt.Sprintf("⚠ The model server refused the request as too large, though it only uses about %s out of %s tokens, so the session is "+
			"not summarized.", strs.Thousands(tokens), strs.Thousands(env.Window)))
		log.Error().Msgf("Provider context rejection not explained by request size (~%s of %s tokens), skipping compression: %s",
			strs.Thousands(tokens), strs.Thousands(env.Window), strs.Head(message, 200))
		// The server may run the model with a smaller window than the one kept for it, so the next turn asks it again
		if host := a.models.Host(); host != nil {
			host.ForgetWindow(settings, env.Route)
		}
		return ended, fmt.Sprintf(rejectionCopy, strs.Thousands(tokens), strs.Thousands(env.Window), model, model), nil
	}
	if !settings.GetBool(contextsconfig.Enabled) {
		return ended, fmt.Sprintf(disabledCopy, model), nil
	}
	if reply, spent := a.spend(r, settings, false, model); spent {
		return ended, reply, nil
	}
	r.mu.Lock()
	attempts := r.cx.attempts
	r.mu.Unlock()
	a.tell(r, retryTooLargeStatus(tokens, attempts, max(settings.GetInt(contextsconfig.MaxAttempts), 1)))
	done, reply, err := a.squeeze(ctx, r, settings, env, engine, tokens, true)
	if err != nil || reply != "" {
		return ended, reply, err
	}
	after := requestTokens(r.counted(), nil, done.after, nil)
	before := requestTokens(r.counted(), nil, done.before, nil)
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
	return ended, fmt.Sprintf(overflowCopy, model), nil
}

// Bytes of the messages as they are sent
func payloadBytes(messages []*sessionsv1.Message) int {
	total := 0
	for _, m := range messages {
		total += len(contexts.Text(m)) + len(m.GetReasoning())
		for _, call := range m.GetToolCalls() {
			total += len(call.GetArguments()) + len(call.GetName())
		}
		for _, media := range m.GetMedia() {
			total += len(media.GetData()) * 4 / 3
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

// toolImagesRefused reports whether the failure is the provider refusing images inside tool results: a refused request with a message
// about an image and about tool content or an unsupported part, and not about image size.
func toolImagesRefused(err error) bool {
	failure, ok := errors.AsType[*provider.APIError](err)
	if !ok || failure.StatusCode != 400 && failure.Kind != provider.ErrInvalidRequest {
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

// The context_management field that asks the provider to compact the session's messages itself, nil when the route does not take it or the
// settings do not ask for it. A Responses route at OpenAI's API or the ChatGPT backend asks it for every model until the provider refuses
// it for the model, which the facts then keep
func nativeCompaction(settings *config.Config, route provider.Route, facts provider.Facts) []map[string]any {
	if !settings.GetBool(contextsconfig.CodexNative) || !settings.GetBool(contextsconfig.Enabled) || settings.GetBool(contextsconfig.CheckpointRequired) ||
		route.Mode != provider.ModeCodexResponses || !facts.Sends(nativeField) {
		return nil
	}
	parsed, err := url.Parse(strings.TrimSpace(route.BaseURL))
	host := ""
	if err == nil {
		host = strings.ToLower(parsed.Hostname())
	}
	if host != "api.openai.com" && host != "chatgpt.com" {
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
