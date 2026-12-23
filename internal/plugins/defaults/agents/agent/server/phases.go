package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// phase indicates the next step after a pre-API context pass.
type phase int

const (
	// Proceed to the model call.
	onward phase = iota
	// Re-read stored messages and restart the step.
	anew
	// End the turn with the returned reply.
	finish
)

// begin resets per-turn compaction and overflow recovery state.
func (r *run) begin() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cx.attempts, r.cx.pressure, r.cx.blocked, r.cx.overflow, r.cx.timedOut = 0, 0, false, false, false
	r.cx.shrink, r.cx.stripTools, r.cx.outputCap = 0, false, 0
	// Refresh per-image pricing on the new turn to pick up updates from other sessions.
	r.cx.imageOn = ""
}

// rebuilt reports and clears the pending prompt-rebuild flag.
func (r *run) rebuilt() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	asked := r.cx.rebuild
	r.cx.rebuild = false
	return asked
}

// outgoing applies per-turn image shrinking and tool-image stripping to request messages.
func (r *run) outgoing(messages []*sessionsv1.Message) []*sessionsv1.Message {
	r.mu.Lock()
	shrink, strip := r.cx.shrink, r.cx.stripTools
	r.mu.Unlock()
	if strip {
		messages = withoutToolImages(messages)
	}
	if shrink > 0 {
		messages, _ = contexts.ShrinkImages(messages, shrink)
	}
	return messages
}

// evictImages strips images from older tool results once the request exceeds provider image limits, tracking retired IDs.
func (a *Agent) evictImages(r *run, messages []*sessionsv1.Message) []*sessionsv1.Message {
	return contexts.EvictToolImages(messages, &r.cx.retired, r.sessionID())
}

// outputCap returns own clamped to any provider-imposed output token limit.
func (r *run) outputCap(own int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cx.outputCap > 0 && (own <= 0 || r.cx.outputCap < own) {
		return r.cx.outputCap
	}
	return own
}

// pressure estimates the next request's token count using the anchored provider count if valid, or a full request estimate.
func (r *run) pressure(history, system, messages []*sessionsv1.Message, definitions []map[string]any) (int, bool) {
	p := r.pricing()
	if tokens, held, _ := p.anchored(history); held {
		return tokens, true
	}
	tokens, _ := p.request(system, messages, definitions)
	return tokens, false
}

// observe records usage from a completed model call, updates image pricing and anchors, and notifies the context engine.
func (a *Agent) observe(r *run, engine contexts.Engine, usage *provider.Usage, history []*sessionsv1.Message) {
	var anchor *contexts.Anchor
	if usage != nil {
		// Calibrate per-image pricing against the previous anchor before replacing it.
		a.calibrate(r, usage, history)
		anchor = contexts.Capture(int(usage.Prompt()), int(usage.Output), history)
		if usage.CacheRead+usage.CacheWrite > 0 {
			r.mu.Lock()
			r.cx.cached++
			r.mu.Unlock()
		}
	}
	a.anchor(r, anchor)
	if engine != nil {
		cleared := engine.Observe(usage)
		r.mu.Lock()
		r.cx.pressure = 0
		if cleared {
			r.cx.attempts = 0
		}
		r.mu.Unlock()
	}
	// Notify watchers of updated context and cost metrics.
	a.changed(r)
}

// calibrate infers per-image token cost from the delta between consecutive provider usage counts.
func (a *Agent) calibrate(r *run, usage *provider.Usage, history []*sessionsv1.Message) {
	host, prompt, p := a.models.Host(), int(usage.Prompt()), r.pricing()
	r.mu.Lock()
	last := r.sent
	r.mu.Unlock()
	if host == nil || prompt <= 0 || last == nil || last.request == nil || last.request.Config == nil {
		return
	}
	delta, held := p.anchor.Delta(history)
	images := contexts.Pictures(delta)
	if !held || images <= 0 {
		return
	}
	textOnly, _, _ := p.anchor.Tokens(history, 0, p.replay.of(history))
	each := (prompt - textOnly) / images
	learned, ok := host.LearnImageCost(last.request.Config, last.route, each)
	if !ok {
		return
	}
	r.mu.Lock()
	r.cx.image.Set(learned)
	r.cx.imageOn = routeKey(last.route)
	r.mu.Unlock()
	log.Info().Msgf("Image token cost calibrated from provider usage: %d images priced %s tokens each (learned %s for %s@%s)", images,
		strs.Thousands(each), strs.Thousands(learned), last.route.Model, httpx.BaseHost(last.route.BaseURL))
}

// anchor updates and persists the provider usage anchor for r (nil clears it).
func (a *Agent) anchor(r *run, anchor *contexts.Anchor) {
	r.mu.Lock()
	unchanged := r.cx.usage == nil && anchor == nil
	r.cx.usage = anchor
	r.mu.Unlock()
	if unchanged {
		return
	}
	if store, err := a.store(); err == nil {
		contexts.SaveAnchor(a.ctx, summaryOf(store, r), r.sessionID(), anchor)
	}
}

// restoreAnchor loads a persisted usage anchor when the run's usage anchor is unset and history still matches.
func (a *Agent) restoreAnchor(ctx context.Context, r *run, history []*sessionsv1.Message) {
	r.mu.Lock()
	held := r.cx.usage != nil
	r.mu.Unlock()
	if held {
		return
	}
	store, err := a.store()
	if err != nil {
		return
	}
	if anchor := contexts.LoadAnchor(ctx, summaryOf(store, r), r.sessionID(), history); anchor != nil {
		r.mu.Lock()
		if r.cx.usage == nil {
			r.cx.usage = anchor
		}
		r.mu.Unlock()
	}
}

// occupancy returns the estimated context size in tokens and whether any portion is estimated.
func (a *Agent) occupancy(ctx context.Context, r *run, history []*sessionsv1.Message) (int, bool) {
	a.restoreAnchor(ctx, r, history)
	return r.measured(history, transcriptMark{})
}

// keepsAnchor reports whether session's model config contains a persisted usage anchor.
func keepsAnchor(session *sessionsv1.Session) bool {
	if session.GetModelConfig() == "" {
		return false
	}
	var settings map[string]json.RawMessage
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) != nil {
		return true
	}
	kept := bytes.TrimSpace(settings[contexts.AnchorKey])
	return len(kept) > 0 && kept[0] == '{'
}

// measured returns the cached context size for history if inputs match, or recomputes and caches it.
func (r *run) measured(history []*sessionsv1.Message, at transcriptMark) (int, bool) {
	p := r.pricing()
	r.mu.Lock()
	last, built, request := r.sized, r.system, r.sent
	r.mu.Unlock()
	// Recompute if a model tokenizer is now available for a previously estimated size.
	if last.set && last.priced(p, built, request) && last.holds(history) && !(last.estimated && p.counter != nil && p.counter.By() != "") {
		// Update the transcript mark when history matches.
		if at.known && last.mark != at {
			last.mark = at
			r.mu.Lock()
			r.sized = last
			r.mu.Unlock()
		}
		return last.tokens, last.estimated
	}
	tokens, estimated := contextSize(p, built, request, history)
	kept := sizing{anchor: p.anchor, image: p.price(), replay: p.replay, system: built, sent: request, messages: make([]sizedMessage, len(history)),
		tokens: tokens, estimated: estimated, set: true, mark: at}
	for i, m := range history {
		kept.messages[i] = sizedOf(m)
	}
	r.mu.Lock()
	r.sized = kept
	r.mu.Unlock()
	return tokens, estimated
}

// unmoved returns the cached context size if the transcript mark and pricing inputs are unchanged.
func (r *run) unmoved(at transcriptMark, restoring bool) (int, bool, bool) {
	if !at.known {
		return 0, false, false
	}
	p := r.pricing()
	r.mu.Lock()
	last := r.sized
	held := last.set && last.mark == at && last.priced(p, r.system, r.sent) && !(p.anchor == nil && restoring)
	r.mu.Unlock()
	// Recompute if a model tokenizer is now available.
	if !held || last.estimated && p.counter != nil && p.counter.By() != "" {
		return 0, false, false
	}
	return last.tokens, last.estimated, true
}

// transcriptMark snapshots store state (database, session, count, last ID, revision) to detect history changes.
type transcriptMark struct {
	database, session     string
	count, last, revision int64
	known                 bool
}

// markOf reads the current transcriptMark for id, returning unknown if the store fails.
func markOf(ctx context.Context, store sessions.Store, id string) transcriptMark {
	database := store.Database()
	count, last, revision, err := store.TranscriptMark(ctx, id)
	if err != nil {
		return transcriptMark{}
	}
	return transcriptMark{database: database, session: id, count: count, last: last, revision: revision, known: true}
}

// contextSize computes the context token count from an anchored usage count or a full request estimate.
func contextSize(p pricing, built *system, last *sentRequest, history []*sessionsv1.Message) (int, bool) {
	if tokens, held, estimated := p.anchored(history); held {
		return tokens, estimated
	}
	var head []*sessionsv1.Message
	var definitions []map[string]any
	if last != nil && last.request != nil {
		definitions = last.request.Tools
	}
	switch {
	case built != nil:
		// Size the prompt as the provider of the last request received it.
		var route provider.Route
		var settings *config.Config
		if last != nil {
			route = last.route
			if last.request != nil {
				settings = last.request.Config
			}
		}
		head = noted(settings, route, built.messages(settings, route, route), history)
	// Fall back to system messages from the last sent request while r.system is cleared.
	case last != nil && last.request != nil:
		for _, m := range last.request.Messages {
			if m.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
				break
			}
			head = append(head, m)
		}
		head = noted(last.request.Config, last.route, head, history)
	}
	tokens, exact := p.request(head, sent(history), definitions)
	return tokens, !exact
}

// sizing caches a computed context token count along with the inputs and message fingerprints used.
type sizing struct {
	anchor    *contexts.Anchor
	image     int
	replay    replays
	system    *system
	sent      *sentRequest
	messages  []sizedMessage
	tokens    int
	estimated bool
	set       bool
	mark      transcriptMark
}

// priced reports whether s matches the current pricing, system prompt, and last sent request.
func (s sizing) priced(p pricing, built *system, last *sentRequest) bool {
	return s.anchor == p.anchor && s.image == p.price() && s.replay.same(p.replay) && s.system == built && s.sent == last
}

// sizedMessage snapshots the message fields relevant to token estimation and anchor matching.
type sizedMessage struct {
	id                                   int64
	role                                 sessionsv1.Role
	text, sent, answers, tool, reasoning string
	calls                                [][3]string
	media                                int
}

// sizedOf builds a sizedMessage snapshot from m.
func sizedOf(m *sessionsv1.Message) sizedMessage {
	out := sizedMessage{id: m.GetId(), role: m.GetRole(), text: m.GetText(), sent: m.GetSent(), answers: m.GetToolCallId(), tool: m.GetToolName(),
		reasoning: m.GetReasoning(), media: len(m.GetMedia())}
	if calls := m.GetToolCalls(); len(calls) > 0 {
		out.calls = make([][3]string, len(calls))
		for i, call := range calls {
			out.calls[i] = [3]string{call.GetId(), call.GetName(), call.GetArguments()}
		}
	}
	return out
}

// holds reports whether history matches the cached message snapshots in order.
func (s sizing) holds(history []*sessionsv1.Message) bool {
	if len(s.messages) != len(history) {
		return false
	}
	for i, m := range history {
		if !s.messages[i].is(m) {
			return false
		}
	}
	return true
}

// is reports whether m matches the cached sizedMessage snapshot.
func (k sizedMessage) is(m *sessionsv1.Message) bool {
	calls := m.GetToolCalls()
	if k.id != m.GetId() || k.role != m.GetRole() || k.text != m.GetText() || k.sent != m.GetSent() || k.answers != m.GetToolCallId() ||
		k.tool != m.GetToolName() || k.reasoning != m.GetReasoning() || k.media != len(m.GetMedia()) || len(k.calls) != len(calls) {
		return false
	}
	for i, call := range calls {
		if k.calls[i] != [3]string{call.GetId(), call.GetName(), call.GetArguments()} {
			return false
		}
	}
	return true
}

// turnStart runs idle and preflight compaction checks at the start of a turn.
func (a *Agent) turnStart(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, idle time.Duration,
	messages []*sessionsv1.Message, tokens int, anchored bool, measure func() int) (phase, error) {
	enabled := settings.GetBool(contextsconfig.Enabled)
	if !enabled {
		if env.Window > 0 && tokens > env.Window {
			a.warnUncompressed(r, tokens, env.Window)
		} else {
			r.rearm()
		}
		return onward, nil
	}
	engine.Turn(messages)
	status := engine.Status()
	idled := false
	if after := settings.GetDuration(contextsconfig.IdleCompact); after > 0 && idle >= after && !status.Awaiting &&
		!strings.HasPrefix(status.Blocked, "cooldown") {
		floor := int(float64(status.Threshold) * status.Target)
		effective := floor
		if status.After > 0 {
			effective = max(effective, status.After+floor)
		}
		if tokens > effective {
			log.Info().Msgf("Idle compaction: %ds idle >= %ds, ~%s tokens > %s floor (last compaction produced ~%s) (session %s)",
				int(idle.Seconds()), int(after.Seconds()), strs.Thousands(tokens), strs.Thousands(floor), contextsOr(status.After),
				env.Session)
			if text := engine.Announce("idle", idleStatus(idle, tokens)); text != "" {
				a.tell(r, text)
			}
			done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "idle", tokens: tokens})
			if err != nil || done.rotated {
				return anew, err
			}
			if done.stored {
				// Re-measure token count after idle compaction for the preflight check below.
				idled, tokens, anchored, status = true, measure(), false, engine.Status()
			}
		}
	}
	deferred := !anchored && engine.Defer(tokens)
	cooldown := strings.HasPrefix(status.Blocked, "cooldown")
	due, why := engine.Due(ctx, tokens)
	switch {
	case deferred:
		log.Info().Msgf("Skipping preflight compression: rough estimate ~%s >= %s is not anchored on real usage (last real provider "+
			"prompt %s), deferring to the next response", strs.Thousands(tokens), strs.Thousands(status.Threshold),
			strs.Thousands(status.Prompt))
	case cooldown:
		log.Info().Msgf("Skipping preflight compression: same-session cooldown active (%s, session %s)", status.Blocked, env.Session)
		if tokens >= status.Threshold {
			a.warnBlocked(r, status.Blocked, tokens, status.Threshold)
		}
	case due:
		if next, err := a.preflight(ctx, r, settings, env, engine, tokens, measure); err != nil || next != onward {
			return next, err
		}
	case why != "":
		a.warnBlocked(r, why, tokens, status.Threshold)
	default:
		r.rearm()
		if !idled && engine.Maintain(messages) {
			log.Info().Msgf("Engine-driven preflight maintenance: engine requested compress() at ~%s tokens (below %s threshold)",
				strs.Thousands(tokens), strs.Thousands(status.Threshold))
			done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "engine_preflight", tokens: tokens})
			if err != nil || done.stored {
				return anew, err
			}
		}
	}
	if idled {
		return anew, nil
	}
	// Prune older turns when the prompt cache is cold.
	if a.cacheCold(r) {
		if stored, err := a.coldPrune(ctx, r, settings, env, engine, tokens); err != nil || stored {
			return anew, err
		}
	}
	return onward, nil
}

func contextsOr(n int) string {
	if n <= 0 {
		return "n/a"
	}
	return strs.Thousands(n)
}

// preflight compacts history repeatedly while above threshold, failing closed if the request cannot fit.
func (a *Agent) preflight(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int,
	measure func() int) (phase, error) {
	status := engine.Status()
	r.rearm()
	log.Info().Msgf("Preflight compression: ~%s tokens >= %s threshold (model %s, ctx %s)", strs.Thousands(tokens),
		strs.Thousands(status.Threshold), env.Route.Model, strs.Thousands(env.Window))
	if text := engine.Announce("preflight", preflightStatus(tokens, status.Threshold)); text != "" {
		a.tell(r, text)
	}
	changed := false
	for range max(settings.GetInt(contextsconfig.MaxAttempts), 1) {
		before := tokens
		done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "preflight", tokens: tokens})
		if err != nil {
			return anew, err
		}
		if done.rotated {
			return anew, nil
		}
		if !done.stored && done.reason == "lock" {
			log.Info().Msgf("Preflight compression deferred: compression lock held by another path (session %s)", env.Session)
			break
		}
		changed = changed || done.stored
		tokens = measure()
		if !done.stored || !shrank(len(done.before), len(done.after), before, tokens) {
			if err := a.failClosed(ctx, r, env, tokens); err != nil {
				return anew, err
			}
			r.mu.Lock()
			r.cx.blocked = true
			r.mu.Unlock()
			break
		}
		if due, _ := engine.Due(ctx, tokens); !due {
			break
		}
		if !another(before, tokens, status.Threshold) {
			r.mu.Lock()
			r.cx.blocked = true
			r.mu.Unlock()
			log.Warn().Msgf("Preflight compression made insufficient progress: ~%s -> ~%s request tokens, skipping additional passes",
				strs.Thousands(before), strs.Thousands(tokens))
			if err := a.failClosed(ctx, r, env, tokens); err != nil {
				return anew, err
			}
			break
		}
	}
	if changed {
		return anew, nil
	}
	return onward, nil
}

// failClosed returns an exhaustedWindow error when preflight compaction times out or cannot fit the request in the window.
func (a *Agent) failClosed(ctx context.Context, r *run, env *contexts.Env, tokens int) error {
	r.mu.Lock()
	timedOut, deferred := r.cx.timedOut, r.cx.deferred
	r.mu.Unlock()
	fits := env.Window > 0 && tokens <= env.Window
	if timedOut {
		if fits {
			log.Warn().Msgf("Preflight compression timed out but the request (~%s tokens) fits the model window (%s), sending it "+
				"uncompressed this turn", strs.Thousands(tokens), strs.Thousands(env.Window))
			return nil
		}
		_, _, err := unfit(ctx, agentfailure.ExitCompressionTimeout, fmt.Sprintf("Summarizing older messages took too long while the "+
			"session was still about %s tokens, so nothing was sent to the model. Type /compress and wait for it to finish, then send your "+
			"message again.", strs.Thousands(tokens)))
		return err
	}
	if env.Window <= 0 || fits || strings.HasPrefix(deferred, "transient:") {
		return nil
	}
	_, _, err := unfit(ctx, agentfailure.ExitCompressionSpent, fmt.Sprintf("Summarizing could not bring this session, at about %s tokens, "+
		"under %s tokens (the model limit), so nothing was sent to the model. Start a new session with /new, because this one can't be made "+
		"smaller.", strs.Thousands(tokens), strs.Thousands(env.Window)))
	return err
}

// preAPI compacts history before an API call when over threshold or recovering from a provider size refusal.
func (a *Agent) preAPI(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, messages []*sessionsv1.Message,
	tokens int, anchored bool) (phase, string, error) {
	status := engine.Status()
	threshold := status.Threshold
	limit := max(settings.GetInt(contextsconfig.MaxAttempts), 1)
	enabled := settings.GetBool(contextsconfig.Enabled)
	r.mu.Lock()
	last := r.cx.pressure
	r.cx.pressure = 0
	overflow := r.cx.overflow && (threshold <= 0 || tokens >= threshold)
	if r.cx.overflow && !overflow {
		r.cx.overflow = false
	}
	if last > 0 && tokens >= threshold && !another(last, tokens, threshold) {
		r.cx.blocked = true
		log.Warn().Msgf("Pre-API compression made insufficient progress: ~%s -> ~%s request tokens, skipping additional preflight passes",
			strs.Thousands(last), strs.Thousands(tokens))
	}
	blocked, attempts := r.cx.blocked, r.cx.attempts
	r.mu.Unlock()
	deferred := !anchored && engine.Defer(tokens)
	cooldown := strings.HasPrefix(status.Blocked, "cooldown")
	eligible := enabled && len(messages) > 1 && attempts < limit
	exhausted := func() (phase, string, error) {
		log.Error().Msgf("Context compression failed after %d attempts. Rebuilt request remains over threshold at ~%s tokens.", limit,
			strs.Thousands(tokens))
		_, _, err := unfit(ctx, agentfailure.ExitCompressionSpent, agentfailure.Site(agentfailure.Overflow, agentfailure.Fields{Model: env.Route.Model}))
		return finish, "", err
	}
	due := false
	if eligible && (!blocked || overflow) && (!deferred || overflow) && !cooldown {
		due, _ = engine.Due(ctx, tokens)
	}
	switch {
	case due:
		r.mu.Lock()
		r.cx.attempts++
		attempts = r.cx.attempts
		r.cx.pressure = tokens
		r.mu.Unlock()
		r.rearm()
		log.Info().Msgf("Pre-API compression: ~%s request tokens >= %s threshold (context=%s, attempt=%d/%d)", strs.Thousands(tokens),
			strs.Thousands(threshold), contextsOr(env.Window), attempts, limit)
		if text := engine.Announce("pre_api", preAPIStatus(tokens)); text != "" {
			a.tell(r, text)
		}
		done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "pre_api", tokens: tokens, bypass: overflow})
		if err != nil {
			return finish, "", err
		}
		r.mu.Lock()
		timedOut := r.cx.timedOut
		r.mu.Unlock()
		if timedOut {
			// A provider size refusal proves the request does not fit, regardless of local estimates.
			if overflow || env.Window <= 0 || tokens > env.Window {
				_, _, err := unfit(ctx, agentfailure.ExitCompressionTimeout, compressionTimeoutReply)
				return finish, "", err
			}
			log.Warn().Msgf("Pre-API compression timed out but the request (~%s tokens) fits the model window (%s), sending it uncompressed",
				strs.Thousands(tokens), strs.Thousands(env.Window))
			r.mu.Lock()
			r.cx.attempts--
			r.cx.pressure = 0
			r.mu.Unlock()
			break
		}
		if !done.stored {
			if _, deferred := a.deferredReply(r); deferred {
				r.mu.Lock()
				r.cx.attempts--
				r.cx.pressure = 0
				r.mu.Unlock()
				break
			}
			// Re-evaluate after a failed overflow recovery so the next pass or cooldown handles it.
			if overflow {
				return anew, "", nil
			}
		}
		if done.stored {
			if a.handoffOnly(ctx, r) {
				log.Info().Msg("Skipping post-compaction model call: reference-only handoff would be the sole active user turn")
				return finish, handoffSkipReply, nil
			}
			return anew, "", nil
		}
	case overflow && cooldown:
		return finish, transientReply, nil
	case overflow && attempts >= limit:
		return exhausted()
	case eligible && !deferred && cooldown:
		a.warnBlocked(r, status.Blocked, tokens, threshold)
	case !enabled && len(messages) > 1 && env.Window > 0 && tokens > env.Window:
		a.warnUncompressed(r, tokens, env.Window)
	}
	if overflow {
		return exhausted()
	}
	return onward, "", nil
}

// postTool runs compaction or proactive tool-result pruning after tool execution.
func (a *Agent) postTool(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int) (string, error) {
	status := engine.Status()
	if status.Awaiting || !settings.GetBool(contextsconfig.Enabled) {
		return "", nil
	}
	limit := max(settings.GetInt(contextsconfig.MaxAttempts), 1)
	r.mu.Lock()
	attempts := r.cx.attempts
	r.mu.Unlock()
	due, why := engine.Due(ctx, tokens)
	if due && attempts < limit {
		r.mu.Lock()
		r.cx.attempts++
		r.mu.Unlock()
		r.rearm()
		a.activity(r, settings, "Summarizing older messages to make room.", false)
		done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "post_tool", tokens: tokens})
		if err != nil {
			return "", err
		}
		if !done.stored && done.reason == "lock" {
			r.mu.Lock()
			r.cx.attempts--
			r.mu.Unlock()
		}
		if done.stored && a.handoffOnly(ctx, r) {
			log.Info().Msg("Skipping post-tool compaction model call: reference-only handoff would be the sole active user turn")
			return handoffSkipReply, nil
		}
		return "", nil
	}
	if due {
		why = fmt.Sprintf("attempts_exhausted:%d", attempts)
	}
	if why != "" {
		a.warnBlocked(r, why, tokens, status.Threshold)
	}
	_, err := a.prune(ctx, r, settings, env, engine, tokens, pruneAsk{cold: a.cacheCold(r), running: true})
	return "", err
}

// pruneAsk configures how prune selects and stores pruned messages.
type pruneAsk struct {
	// Prompt cache is expired, so pruning does not invalidate cached prefixes.
	cold bool
	// Preserve messages from the current turn's user message onward.
	running bool
	// Prune only messages before the current turn's user message in place.
	before bool
}

// prune trims old tool outputs using the context engine and persists the changes unless checkpoints are required.
func (a *Agent) prune(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int,
	ask pruneAsk) (map[int64]*sessionsv1.Message, error) {
	gated := settings.GetBool(contextsconfig.CheckpointRequired)
	if gated && tokens > 0 {
		r.withhold(settings, tokens)
		return nil, nil
	}
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	_, _, revision, err := store.TranscriptMark(ctx, env.Session)
	if err != nil {
		return nil, err
	}
	history, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil || len(history) == 0 {
		return nil, err
	}
	if tokens <= 0 {
		tokens = r.requestSize(history)
	}
	if gated {
		r.withhold(settings, tokens)
		return nil, nil
	}
	messages, start := history, -1
	switch {
	case ask.before:
		// Skip before-turn pruning on the first turn or when the turn's starting message is missing.
		at := r.turnMessage(ctx, history)
		if at <= 0 || at >= len(history) {
			return nil, nil
		}
		messages = history[:at]
	case ask.running:
		start = r.turnMessage(ctx, history)
	}
	pruned, count, patch := engine.Prune(ctx, env, messages, tokens, contexts.Pruning{Cold: ask.cold, TurnStart: start})
	if count == 0 {
		return nil, nil
	}
	if same(messages, pruned) {
		engine.Pruned(false, false)
		tools.DiscardArchives(writtenArchives(settings, messages, pruned))
		return nil, nil
	}
	var stored, kept bool
	if ask.before {
		// Full rewrites reassign message IDs including the active turn, so before-turn prunes require in-place writes.
		var settled bool
		if stored, settled, err = a.rewritePruned(ctx, r, store, env, messages, pruned, patch); !settled {
			log.Info().Msgf("Cold prune at turn start skipped: messages cannot be rewritten in place (session %s)",
				env.Session)
			err = nil
		}
		kept = stored
	} else {
		stored, kept, err = a.storePruned(ctx, r, store, env, messages, pruned, revision, patch)
	}
	engine.Pruned(stored, kept)
	// Discard newly written archive files when the prune was not stored.
	if _, stopped := errors.AsType[*workers.Stopped](err); !stored && (err == nil || stopped) {
		tools.DiscardArchives(writtenArchives(settings, messages, pruned))
	}
	if err != nil {
		log.Debug().Msgf("Proactive tool-result prune failed, so it is skipped: %v", err)
		return nil, nil
	}
	if !stored {
		return nil, nil
	}
	p := r.pricing()
	before, after := p.estimate(messages), p.estimate(pruned)
	log.Info().Msgf("Proactive prune: %s cut to one-line summaries (session=%s, ~%s -> ~%s tokens)", strs.Count(count, "old tool result"),
		env.Session, strs.Thousands(before), strs.Thousands(after))
	a.anchor(r, nil)
	a.tools.Compacted(settings, env.Session)
	a.publish(ctx, r, settings, hooks.PruneRecord(env.Session, before, after, len(pruned), count), env.Session)
	// Publish the new context usage immediately after rewriting history.
	a.changed(r)
	changed := map[int64]*sessionsv1.Message{}
	if len(pruned) == len(messages) {
		for i, m := range messages {
			if m.GetId() > 0 && !proto.Equal(m, pruned[i]) {
				changed[m.GetId()] = pruned[i]
			}
		}
	}
	return changed, nil
}

// withhold blocks proactive pruning while checkpoints are required so summaries remain the sole context-reducing path.
func (r *run) withhold(settings *config.Config, tokens int) {
	if trigger := settings.GetInt(contextsconfig.PruneTokens); trigger <= 0 || tokens < trigger {
		return
	}
	r.mu.Lock()
	told := r.cx.withheld
	r.cx.withheld = true
	r.mu.Unlock()
	if !told {
		log.Warn().Msgf("%s is enabled, so proactive tool-result pruning is withheld to preserve checkpoint-gated summaries (session %s)",
			contextsconfig.CheckpointRequired, r.sessionID())
	}
}

// turnMessage returns the index of the user message that started the current turn, or len(history) if not found.
func (r *run) turnMessage(ctx context.Context, history []*sessionsv1.Message) int {
	r.mu.Lock()
	row := r.turnRow
	r.mu.Unlock()
	if row > 0 {
		for i := len(history) - 1; i >= 0; i-- {
			if history[i].GetId() != row {
				continue
			}
			if history[i].GetRole() == sessionsv1.Role_ROLE_USER {
				return i
			}
			break
		}
	}
	said := ""
	if th := turningOf(ctx); th != nil {
		said = strings.TrimSpace(th.message)
	}
	fallback := -1
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m.GetRole() != sessionsv1.Role_ROLE_USER || m.GetDisplay() == "steer" {
			continue
		}
		if said != "" && (strings.TrimSpace(m.GetText()) == said || strings.TrimSpace(contexts.Text(m)) == said) {
			return i
		}
		view := m
		if contexts.IsSummary(m) {
			if view = contexts.Unwrap(m); view == nil {
				continue
			}
		}
		if said != "" && strings.TrimSpace(contexts.Text(view)) == said {
			return i
		}
		if fallback < 0 && contexts.RealUser(view) {
			fallback = i
		}
	}
	if fallback >= 0 {
		return fallback
	}
	return len(history)
}

// writtenArchives returns unreferenced archive file paths created by a prune.
func writtenArchives(cfg *config.Config, history, pruned []*sessionsv1.Message) []string {
	read := map[string]bool{}
	for _, m := range history {
		for _, call := range m.GetToolCalls() {
			var args map[string]any
			if json.Unmarshal([]byte(call.GetArguments()), &args) == nil {
				if path, _ := args["path"].(string); tools.Archived(cfg, strings.TrimSpace(path)) != "" {
					read[filepath.ToSlash(tools.Archived(cfg, strings.TrimSpace(path)))] = true
				}
			}
		}
	}
	var paths []string
	for i := range min(len(history), len(pruned)) {
		line := contexts.Text(pruned[i])
		if !tools.ArchivePointer(line) || tools.ArchivePointer(contexts.Text(history[i])) {
			continue
		}
		_, pointer, _ := strings.Cut(line, " — full result: ")
		pointer, _, _ = strings.Cut(pointer, "\n")
		if pointer = strings.TrimSpace(pointer); pointer != "" && !read[pointer] {
			paths = append(paths, hostArchive(cfg, pointer))
		}
	}
	return paths
}

// coldPrune prunes prior turns in place at the start of a turn when the prompt cache is cold.
func (a *Agent) coldPrune(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int) (bool,
	error) {
	r.mu.Lock()
	blocked := r.cx.blocked
	r.mu.Unlock()
	if engine == nil || blocked || !settings.GetBool(contextsconfig.Enabled) {
		return false, nil
	}
	changed, err := a.prune(ctx, r, settings, env, engine, tokens, pruneAsk{cold: true, before: true})
	return changed != nil, err
}

// routeOffload prunes stored history once before the first request on a new route, preserving the active turn.
func (a *Agent) routeOffload(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine,
	messages []*sessionsv1.Message) []*sessionsv1.Message {
	if engine == nil || len(messages) == 0 || !settings.GetBool(contextsconfig.Enabled) || !a.cacheMoved(r) {
		return messages
	}
	r.mu.Lock()
	key := offloadKey{route: routeKey(env.Route), cached: r.cx.cached}
	seen := r.cx.offloaded == key
	r.cx.offloaded = key
	r.mu.Unlock()
	if seen {
		return messages
	}
	changed, err := a.prune(ctx, r, settings, env, engine, 0, pruneAsk{cold: true, running: true})
	if err != nil {
		log.Debug().Str("session", env.Session).Err(err).Msg("Failed to read session during route-change offload")
		return messages
	}
	if len(changed) == 0 {
		return messages
	}
	out := slices.Clone(messages)
	for i, m := range out {
		pruned, ok := changed[m.GetId()]
		if !ok || m.GetId() <= 0 {
			continue
		}
		// Keep media attached to the in-flight message after pruning.
		shown := sent([]*sessionsv1.Message{pruned})[0]
		if len(shown.GetMedia()) > 0 {
			shown = proto.CloneOf(shown)
			shown.Media = m.GetMedia()
		}
		out[i] = shown
	}
	return out
}

// offloadCold prunes an idle session's history when its prompt cache expires.
func (a *Agent) offloadCold(ctx context.Context, r *run, settings *config.Config) (bool, error) {
	if !settings.GetBool(contextsconfig.Enabled) {
		return false, nil
	}
	r.mu.Lock()
	busy := r.busy || r.cx.running
	r.mu.Unlock()
	if busy {
		return false, nil
	}
	instance, route, err := a.current(r)
	if err != nil {
		return false, err
	}
	env := a.contextEnv(ctx, r, settings, instance, route, a.helpers(r, settings, route))
	engine := a.engine(r, env)
	if engine == nil {
		return false, nil
	}
	changed, err := a.prune(ctx, r, settings, env, engine, 0, pruneAsk{cold: true})
	return changed != nil, err
}

// storePruned persists pruned messages in place when possible, falling back to a full rewrite unless the transcript changed concurrently.
func (a *Agent) storePruned(ctx context.Context, r *run, store sessions.Store, env *contexts.Env, history, pruned []*sessionsv1.Message,
	revision int64, patch map[string]any) (bool, bool, error) {
	stored, settled, refused := a.rewritePruned(ctx, r, store, env, history, pruned, patch)
	if settled {
		return stored, stored, refused
	}
	if refused != nil {
		log.Info().Msgf("Proactive prune: in-place rewrite refused (%v), so a full rewrite is used (session %s)", refused, env.Session)
	}
	if err := a.rewrite(ctx, r, store, env, history, pruned, revision, patch); err != nil {
		// Any non-row-staleness error from a receipt stream is a store failure.
		if _, stopped := errors.AsType[*workers.Stopped](err); !stopped && errors.Is(err, fault.ErrHeldRowRewritten) {
			log.Info().Msgf("Proactive tool-result prune skipped: transcript changed after read (session %s)", env.Session)
			return false, false, nil
		}
		return false, false, err
	}
	return true, true, nil
}

// rewritePruned updates modified messages in place, returning (stored, settled, err).
func (a *Agent) rewritePruned(ctx context.Context, r *run, store sessions.Store, env *contexts.Env, history, pruned []*sessionsv1.Message,
	patch map[string]any) (bool, bool, error) {
	changes, inPlace := prunedChanges(history, pruned)
	if !inPlace || r.writesThroughOn(env.Session) != nil {
		return false, false, nil
	}
	r.writing.Lock()
	_, err := store.RewritePruned(ctx, env.Session, changes, patch)
	r.writing.Unlock()
	switch {
	case err == nil:
		return true, true, nil
	// Check stale-row errors before unresolved errors so full rewrite never overwrites newer writes.
	case errors.Is(err, fault.ErrPruneRowStale):
		log.Info().Msgf("Proactive tool-result prune skipped: a target message changed after read (session %s)",
			env.Session)
		return false, true, nil
	case errors.Is(err, fault.ErrPruneRowUnresolved):
		return false, false, err
	}
	return false, true, err
}

// prunedChanges computes in-place message diffs when history and pruned have matching lengths and stored IDs.
func prunedChanges(history, pruned []*sessionsv1.Message) ([]sessions.PrunedChange, bool) {
	if len(history) != len(pruned) {
		return nil, false
	}
	var changes []sessions.PrunedChange
	for i, original := range history {
		replacement := pruned[i]
		if original.GetId() <= 0 || replacement == nil || replacement.GetId() != 0 && replacement.GetId() != original.GetId() {
			return nil, false
		}
		if !proto.Equal(original, replacement) {
			changes = append(changes, sessions.PrunedChange{Original: original, Before: original, Replacement: replacement})
		}
	}
	return changes, true
}

// rewrite persists rewritten history via Compact or the receipt stream compaction path.
func (a *Agent) rewrite(ctx context.Context, r *run, store sessions.Store, env *contexts.Env, history, rewritten []*sessionsv1.Message,
	revision int64, patch map[string]any) error {
	r.writing.Lock()
	defer r.writing.Unlock()
	through, stored := history[len(history)-1].GetId(), storable(history, rewritten, true)
	if stream := r.writesThroughOn(env.Session); stream != nil {
		return a.compactThrough(ctx, store, stream, env.Session, workers.Compaction{Messages: stored, Patch: patch, Watermark: &through,
			HeldForCAS: casRows(history)})
	}
	return store.Compact(ctx, env.Session, through, revision, stored, history, patch)
}

// finished runs turn-end context engine maintenance and preparation.
func (a *Agent) finished(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine) error {
	store, err := a.store()
	if err != nil {
		return err
	}
	_, _, revision, err := store.TranscriptMark(ctx, env.Session)
	if err != nil {
		return err
	}
	history, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil || len(history) == 0 {
		return err
	}
	began := time.Now()
	result, err := engine.Finished(ctx, env, history)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		log.Debug().Str("session", env.Session).Err(err).Msg("context engine turn-end work failed")
	}
	switch {
	case result != nil && len(result.Messages) > 0 && !same(history, result.Messages):
		if err := a.rewrite(ctx, r, store, env, history, result.Messages, revision, nil); err != nil {
			log.Warn().Str("session", env.Session).Err(err).Msg("Failed to store turn-end context rewrite")
			_, stopped := errors.AsType[*workers.Stopped](err)
			stale := !stopped && (errors.Is(err, fault.ErrHeldRowRewritten) || errors.Is(err, fault.ErrCompressionPublishRefused))
			engine.Settled(contexts.Outcome{Failure: err.Error(), Stale: stale, Finished: true})
			// Treat concurrent transcript updates as stale generation rather than failure.
			outcome := "summarize_failed"
			if result.Record.Method == "micro_defrag" {
				outcome = "defrag_failed"
			}
			if stale {
				outcome = "stale_generation"
			}
			a.publish(ctx, r, settings, microRecord(r.pricing(), engine, env.Session, outcome, history, history, result.Record.AuxModel,
				time.Since(began)), env.Session)
		} else {
			engine.Settled(contexts.Outcome{Stored: true, Size: r.pricing().sized(result.Messages), Finished: true})
			a.anchor(r, nil)
			// Trim cached memory for replaced messages.
			if a.contexts != nil {
				a.contexts.Trim(settings, contexts.Trimming{Reason: contexts.TrimSummary})
			}
			a.tools.Compacted(settings, env.Session)
			// Any stored rewrite counts as a committed pass.
			outcome := "absorbed"
			if result.Record.Method == "micro_defrag" {
				outcome = "defrag"
			}
			a.publish(ctx, r, settings, microRecord(r.pricing(), engine, env.Session, outcome, history, result.Messages, result.Record.AuxModel,
				time.Since(began)), env.Session)
			a.changed(r)
			history = result.Messages
		}
	case result != nil && result.Record.Failure != "":
		// Record failures for passes that wrote no messages.
		a.publish(ctx, r, settings, microRecord(r.pricing(), engine, env.Session, result.Record.Failure, history, history,
			result.Record.AuxModel, time.Since(began)), env.Session)
	case result != nil && result.Record.Method == "micro_defrag":
		// A defrag that only updated the rolling summary still counts as a committed pass.
		a.publish(ctx, r, settings, microRecord(r.pricing(), engine, env.Session, "defrag", history, history, result.Record.AuxModel,
			time.Since(began)), env.Session)
	}
	engine.Prepare(a.ctx, env, history, "turn-end")
	return nil
}

// microRecord builds the hook payload for a turn-end micro pass.
func microRecord(p pricing, engine contexts.Engine, session, outcome string, before, after []*sessionsv1.Message, aux string,
	took time.Duration) map[string]any {
	status := engine.Status()
	return hooks.MicroRecord(map[string]any{"outcome": outcome, "session_id": session, "tokens_before": p.estimate(before),
		"tokens_after": p.estimate(after), "messages_before": len(before), "messages_after": len(after), "duration_ms": took,
		"threshold_tokens": status.Threshold, "context_limit": status.Window, "aux_model": aux})
}

// handoffOnly reports whether the latest user-role message is a handoff summary with no user prompt.
func (a *Agent) handoffOnly(ctx context.Context, r *run) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return false
	}
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL || len(m.GetToolCalls()) > 0 {
			return false
		}
		if m.GetRole() != sessionsv1.Role_ROLE_USER {
			return false
		}
		if contexts.RealUser(m) {
			return false
		}
		if contexts.IsSummary(m) {
			text := strings.TrimSpace(contexts.Text(m))
			return text == strings.TrimSpace(contexts.HandoffOnly(text))
		}
	}
	return false
}

// ending converts a context stop reply into a nil notice or an error.
func (a *Agent) ending(r *run, reply string) error {
	if reply == handoffSkipReply {
		a.tell(r, reply)
		return nil
	}
	return errors.New(reply)
}

// selected lets the context engine pick messages for the next request, falling back to request on invalid output.
func selected(r *run, engine contexts.Engine, request, conversation []*sessionsv1.Message, window int) []*sessionsv1.Message {
	var incoming *sessionsv1.Message
	for i := len(conversation) - 1; i >= 0; i-- {
		if contexts.RealUser(conversation[i]) {
			incoming = conversation[i]
			break
		}
	}
	picked := engine.Select(request, conversation, incoming, window)
	if picked == nil {
		return request
	}
	if len(picked) == 0 || slices.Contains(picked, nil) {
		log.Warn().Msgf("Context engine select_context returned an invalid value (not a non-empty list of dicts), ignoring (session=%s)",
			r.sessionID())
		return request
	}
	return picked
}
