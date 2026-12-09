package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What the turn does after a pass of context management before a model call
type phase int

const (
	// Goes on to the model call
	onward phase = iota
	// The messages changed, so the step starts again from the stored ones without counting
	anew
	// The turn ends with the reply given
	finish
)

// Fresh compaction state of a turn as it starts
func (r *run) begin() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cx.attempts, r.cx.pressure, r.cx.blocked, r.cx.overflow, r.cx.timedOut = 0, 0, false, false, false
	r.cx.shrink, r.cx.stripTools, r.cx.outputCap = 0, false, 0
}

// Whether a compaction asked for the prompt of the turn to be built again, which this call takes
func (r *run) rebuilt() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	asked := r.cx.rebuild
	r.cx.rebuild = false
	return asked
}

// The messages as the next request sends them, pictures shrunk or tool pictures left out after a provider refused them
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

// Output tokens the next request asks for: the model's own, clamped after a provider stated less room
func (r *run) outputCap(own int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cx.outputCap > 0 && (own <= 0 || r.cx.outputCap < own) {
		return r.cx.outputCap
	}
	return own
}

// Size of the next request in tokens: the provider's count of the newest request with what came since estimated, otherwise an estimate of
// the whole. Whether it rests on the provider's count. The history is the session's messages as stored, which the count's anchor
// fingerprints
func (r *run) pressure(history, system, messages []*sessionsv1.Message, definitions []map[string]any) (int, bool) {
	r.mu.Lock()
	anchor, counter := r.cx.usage, r.cx.counter
	r.mu.Unlock()
	if tokens, held, _ := anchor.Counted(history, counter); held {
		return tokens, true
	}
	return requestTokens(counter, system, messages, definitions), false
}

// Takes what the newest model call took: the engine told, the count it gave kept with the session as the start of later ones, and the
// attempts of the turn given back once a compaction it confirms cleared the trigger
func (a *Agent) observe(r *run, engine contexts.Engine, usage *provider.Usage, history []*sessionsv1.Message) {
	var anchor *contexts.Anchor
	if usage != nil {
		anchor = contexts.Capture(int(usage.Prompt()), int(usage.Output), history)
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
	// The dials of the session's window follow every call: its context and what its calls cost
	a.changed(r)
}

// Sets the provider's count the session's context is measured from, nil forgetting it once the messages changed under it, kept with the
// session for the next process to start from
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

// Takes up the count kept with the session when the run has none and the messages still begin with what it priced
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

// Size of the session's context for the views of it: the provider's count with what came since estimated, otherwise an estimate; whether
// any of it is estimated
func (a *Agent) occupancy(ctx context.Context, r *run, history []*sessionsv1.Message) (int, bool) {
	a.restoreAnchor(ctx, r, history)
	return r.measured(history, transcriptMark{})
}

// Whether the session's record keeps a count of the provider's under its model settings, which restoreAnchor would take up: false only
// where the store's own reading of it would find none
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

// Size of the session's context the messages make on the count the run holds, as occupancy gives it: the last size worked out when the
// count is the same and the messages say the same, which gives the same size again, otherwise worked out again and kept for the next time.
// The mark is where the transcript stood as the store told it before the messages were read, kept with the size when it is known
func (r *run) measured(history []*sessionsv1.Message, at transcriptMark) (int, bool) {
	r.mu.Lock()
	anchor, last, counter := r.cx.usage, r.sized, r.cx.counter
	r.mu.Unlock()
	// A size estimated before the model's tokenizer was at hand is worked out again once it is
	if last.set && last.anchor == anchor && last.holds(history) && !(last.estimated && counter != nil && counter.By() != "") {
		// The messages read after the mark say what the size kept was worked out from, so the size stands under the mark
		if at.known && last.mark != at {
			last.mark = at
			r.mu.Lock()
			r.sized = last
			r.mu.Unlock()
		}
		return last.tokens, last.estimated
	}
	tokens, estimated := contextSize(anchor, history, counter)
	kept := sizing{anchor: anchor, messages: make([]sizedMessage, len(history)), tokens: tokens, estimated: estimated, set: true, mark: at}
	for i, m := range history {
		kept.messages[i] = sizedOf(m)
	}
	r.mu.Lock()
	r.sized = kept
	r.mu.Unlock()
	return tokens, estimated
}

// unmoved returns the context size saved at the last calculation while the transcript mark is unchanged and the size rests on the same
// usage count. A restoring run without a usage count takes its count from the record, so the saved size is not reused then. An estimated
// size is not reused when the model's tokenizer is available. It returns false in those cases and when the store did not report a mark.
func (r *run) unmoved(at transcriptMark, restoring bool) (int, bool, bool) {
	if !at.known {
		return 0, false, false
	}
	r.mu.Lock()
	last, counter := r.sized, r.cx.counter
	held := last.set && last.mark == at && last.anchor == r.cx.usage && !(r.cx.usage == nil && restoring)
	r.mu.Unlock()
	// A size estimated before the model's tokenizer was at hand is worked out again once it is
	if !held || last.estimated && counter != nil && counter.By() != "" {
		return 0, false, false
	}
	return last.tokens, last.estimated, true
}

// Where the transcript of a session stood as the store told it: the database it was read from, the session, how many messages it stored,
// the highest id among them and the count its edits in place move. Of the same database and session, the same mark is the same messages
type transcriptMark struct {
	database, session     string
	count, last, revision int64
	known                 bool
}

// Where the transcript of the session stands now, unknown when the store could not tell. The database is named before the mark is read,
// so a file the store opens in place of another after the name is read leaves a mark that the next look, which reads the new name, finds
// moved
func markOf(ctx context.Context, store sessions.Store, id string) transcriptMark {
	database := store.Database()
	count, last, revision, err := store.TranscriptMark(ctx, id)
	if err != nil {
		return transcriptMark{}
	}
	return transcriptMark{database: database, session: id, count: count, last: last, revision: revision, known: true}
}

// Size of the context the messages make: the provider's count with what came since counted when the count still holds for them, otherwise
// the whole counted, each count made with the model's own tokenizer where the counter has it and estimated otherwise. Whether any of it is
// estimated
func contextSize(anchor *contexts.Anchor, history []*sessionsv1.Message, counter contexts.Counter) (int, bool) {
	if tokens, held, estimated := anchor.Counted(history, counter); held {
		return tokens, estimated
	}
	tokens, exact := requestCount(counter, nil, sent(history), nil)
	return tokens, !exact
}

// A size of the session's context worked out, with the count it rested on, what of each message it was worked out from and where the
// transcript stood as they were read, when the store told it. A count is never changed once taken, so the same count is the same pointer
type sizing struct {
	anchor    *contexts.Anchor
	messages  []sizedMessage
	tokens    int
	estimated bool
	set       bool
	mark      transcriptMark
}

// What of a message the size of a context is worked out from, both by the estimate and by the fingerprints of a count: its role, its text
// and the text the model was sent, the call it answers and its tool, its reasoning, the calls it makes and how many pictures it carries
type sizedMessage struct {
	role                                 sessionsv1.Role
	text, sent, answers, tool, reasoning string
	calls                                [][3]string
	media                                int
}

// What of the message the size of a context is worked out from
func sizedOf(m *sessionsv1.Message) sizedMessage {
	out := sizedMessage{role: m.GetRole(), text: m.GetText(), sent: m.GetSent(), answers: m.GetToolCallId(), tool: m.GetToolName(),
		reasoning: m.GetReasoning(), media: len(m.GetMedia())}
	if calls := m.GetToolCalls(); len(calls) > 0 {
		out.calls = make([][3]string, len(calls))
		for i, call := range calls {
			out.calls[i] = [3]string{call.GetId(), call.GetName(), call.GetArguments()}
		}
	}
	return out
}

// Whether the messages say what the size was worked out from, each in its place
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

// Whether the message says what this was taken from
func (k sizedMessage) is(m *sessionsv1.Message) bool {
	calls := m.GetToolCalls()
	if k.role != m.GetRole() || k.text != m.GetText() || k.sent != m.GetSent() || k.answers != m.GetToolCallId() || k.tool != m.GetToolName() ||
		k.reasoning != m.GetReasoning() || k.media != len(m.GetMedia()) || len(k.calls) != len(calls) {
		return false
	}
	for i, call := range calls {
		if k.calls[i] != [3]string{call.GetId(), call.GetName(), call.GetArguments()} {
			return false
		}
	}
	return true
}

// Compaction as a turn starts: a session resumed after the idle limit compacted when it is over the floor the last compaction raised, then
// passes while the request is over the trigger, up to max_attempts. An engine that keeps its own budget asked for one below it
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
				// The preflight below weighs what the idle compaction left
				idled, tokens, anchored, status = true, measure(), false, engine.Status()
			}
		}
	}
	deferred := !anchored && engine.Defer(tokens)
	cooldown := strings.HasPrefix(status.Blocked, "cooldown")
	due, why := engine.Due(tokens)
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
		next, err := a.preflight(ctx, r, settings, env, engine, tokens, measure)
		if idled && next == onward {
			next = anew
		}
		return next, err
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
	return onward, nil
}

func contextsOr(n int) string {
	if n <= 0 {
		return "n/a"
	}
	return strs.Thousands(n)
}

// Passes at the start of a turn while the request is over the trigger, up to max_attempts. A turn whose request can't be brought under
// the window fails before its model call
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
			if err := a.failClosed(r, env, tokens); err != nil {
				return anew, err
			}
			r.mu.Lock()
			r.cx.blocked = true
			r.mu.Unlock()
			break
		}
		if due, _ := engine.Due(tokens); !due {
			break
		}
		if !another(before, tokens, status.Threshold) {
			r.mu.Lock()
			r.cx.blocked = true
			r.mu.Unlock()
			log.Warn().Msgf("Preflight compression made insufficient progress: ~%s -> ~%s request tokens, skipping additional passes",
				strs.Thousands(before), strs.Thousands(tokens))
			if err := a.failClosed(r, env, tokens); err != nil {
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

// Stops a turn before its model call when the request is still over the model's window: its compression timed out, or it could not shrink
// it and nothing holds it off for a moment
func (a *Agent) failClosed(r *run, env *contexts.Env, tokens int) error {
	if env.Window <= 0 || tokens <= env.Window {
		r.mu.Lock()
		timedOut := r.cx.timedOut
		r.mu.Unlock()
		if timedOut && env.Window > 0 {
			log.Warn().Msgf("Preflight compression timed out but the request (~%s tokens) fits the model window (%s), sending it "+
				"uncompressed this turn", strs.Thousands(tokens), strs.Thousands(env.Window))
		}
		return nil
	}
	r.mu.Lock()
	timedOut, deferred := r.cx.timedOut, r.cx.deferred
	r.mu.Unlock()
	if timedOut {
		return fmt.Errorf("Summarizing older messages took too long while the session was still about %s tokens, so nothing was sent to the "+
			"model. Type /compress and wait for it to finish, then send your message again.", strs.Thousands(tokens))
	}
	if strings.HasPrefix(deferred, "transient:") {
		return nil
	}
	return fmt.Errorf("Summarizing could not bring this session, at about %s tokens, under the %s the model can read, so nothing was sent to "+
		"the model. Start a new session with /new, because this one can't be made smaller.", strs.Thousands(tokens), strs.Thousands(env.Window))
}

// Compaction before a model call later in the turn, when the request grew over the trigger or a provider refused the last one for its
// size. The reply the turn ends with when it can't go on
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
		return finish, fmt.Sprintf(overflowCopy, env.Route.Model), nil
	}
	due := false
	if eligible && (!blocked || overflow) && (!deferred || overflow) && !cooldown {
		due, _ = engine.Due(tokens)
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
			return finish, compressionTimeoutReply, nil
		}
		if !done.stored {
			if _, deferred := a.deferredReply(r); deferred {
				r.mu.Lock()
				r.cx.attempts--
				r.cx.pressure = 0
				r.mu.Unlock()
				break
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

// Compaction after a round of tool results pushed the request over the trigger, otherwise the warning that it is held off and the early
// trim of old tool output. The reply the turn ends with when the compaction leaves nothing to answer
func (a *Agent) postTool(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int) (string, error) {
	status := engine.Status()
	if status.Awaiting || !settings.GetBool(contextsconfig.Enabled) {
		return "", nil
	}
	limit := max(settings.GetInt(contextsconfig.MaxAttempts), 1)
	r.mu.Lock()
	attempts := r.cx.attempts
	r.mu.Unlock()
	due, why := engine.Due(tokens)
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
	return "", a.prune(ctx, r, settings, env, engine, tokens)
}

// Early trim of old tool output once the session passes its size, stored in place of the messages it shortens
func (a *Agent) prune(ctx context.Context, r *run, settings *config.Config, env *contexts.Env, engine contexts.Engine, tokens int) error {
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
	pruned, count, patch := engine.Prune(ctx, env, history, tokens)
	if count == 0 {
		return nil
	}
	if same(history, pruned) {
		engine.Pruned(false, false)
		return nil
	}
	stored, kept, err := a.storePruned(ctx, r, store, env, history, pruned, revision, patch)
	engine.Pruned(stored, kept)
	if err != nil {
		log.Debug().Msgf("proactive tool-result prune failed; skipping: %v", err)
		return nil
	}
	if !stored {
		return nil
	}
	log.Info().Msgf("Proactive prune: %s cut to one-line summaries (session=%s, ~%s -> ~%s tokens)", strs.Count(count, "old tool result"),
		env.Session, strs.Thousands(contexts.Estimate(history)), strs.Thousands(contexts.Estimate(pruned)))
	a.anchor(r, nil)
	a.tools.Compacted(settings, env.Session)
	a.postCompaction(ctx, settings, env.Session, env.Session, "prune_tool_results", "proactive_prune", contexts.Estimate(history), contexts.Estimate(pruned), 0,
		nil)
	return nil
}

// Stores what a prune shortened, and whether it stored it. Each stored message the prune changed is rewritten where it is stored, its
// original kept for the user, and every other message stays as it is. A change the store can't name exactly stores the whole pruned list
// through rewrite instead. Nothing is stored when another writer changed a pruned message after it was read, or changed the transcript in
// place since the revision the full rewrite holds, because the next step reads the newer transcript. The patch is stored in the write that
// stores the messages on either path, and kept tells whether it was. A turn that writes through its receipt stream has no write there that
// rewrites a row where it is stored, so its prune is stored whole as the stream's compaction, the write upstream's worker sends it as
func (a *Agent) storePruned(ctx context.Context, r *run, store sessions.Store, env *contexts.Env, history, pruned []*sessionsv1.Message,
	revision int64, patch map[string]any) (bool, bool, error) {
	if changes, inPlace := prunedChanges(history, pruned); inPlace && r.writesThroughOn(env.Session) == nil {
		r.writing.Lock()
		_, err := store.RewritePruned(ctx, env.Session, changes, patch)
		r.writing.Unlock()
		switch {
		case err == nil:
			return true, true, nil
		// A stale row is a kind of unresolved one, so it is told apart first: the full rewrite never stores a transcript another writer
		// moved past
		case errors.Is(err, fault.ErrPruneRowStale):
			log.Info().Msgf("Proactive tool-result prune skipped: a pruned message changed in the store after it was read (session %s)",
				env.Session)
			return false, false, nil
		case !errors.Is(err, fault.ErrPruneRowUnresolved):
			return false, false, err
		}
		log.Info().Msgf("Proactive prune: in-place rewrite refused (%v); using the full rewrite (session %s)", err, env.Session)
	}
	if err := a.rewrite(ctx, r, store, env, history, pruned, revision, patch); err != nil {
		// A stream that took no write because an earlier one failed is a failure of the store, whatever that failure was
		if _, stopped := errors.AsType[*workers.Stopped](err); !stopped && errors.Is(err, fault.ErrHeldRowRewritten) {
			log.Info().Msgf("Proactive tool-result prune skipped: the transcript changed in place after it was read (session %s)", env.Session)
			return false, false, nil
		}
		return false, false, err
	}
	return true, true, nil
}

// Each stored message a prune changed, with the message as it was read, and whether the changes can be rewritten where they are stored:
// the pruned list holds one message for each message read, in the same order, and every message read is stored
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

// Stores messages an engine rewrote without summarising in place of the session's, its originals kept for the user. The patch changes the
// session's model settings in the same write. Refused with sessions.ErrStale when a message read was changed in place since the revision
// the messages were read at. While the run writes through a receipt stream, the rewrite is the stream's compaction under no summary lock,
// which the messages read fence in its write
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

// Work at the end of a turn: an engine that folds each finished exchange into a running summary told, its result stored, and a summary
// prepared ahead of the next compaction once the session nears the trigger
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
	result, err := engine.Finished(ctx, env, history)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		log.Debug().Str("session", env.Session).Err(err).Msg("context engine turn-end work failed")
	}
	if result != nil && len(result.Messages) > 0 && !same(history, result.Messages) {
		if err := a.rewrite(ctx, r, store, env, history, result.Messages, revision, nil); err != nil {
			log.Warn().Str("session", env.Session).Err(err).Msg("Could not store the context the engine rewrote at the end of the turn")
			engine.Settled(contexts.Outcome{Failure: err.Error()})
		} else {
			engine.Settled(contexts.Outcome{Stored: true, Tokens: contexts.Estimate(result.Messages)})
			a.anchor(r, nil)
			// The messages the rewrite replaced are memory no longer used, which goes back to the system
			if a.contexts != nil {
				a.contexts.Trim(settings, contexts.Trimming{Reason: contexts.TrimSummary})
			}
			a.tools.Compacted(settings, env.Session)
			a.postCompaction(ctx, settings, env.Session, env.Session, "micro_summarize", "between_turns", contexts.Estimate(history),
				contexts.Estimate(result.Messages), len(history)-len(result.Messages), nil)
			history = result.Messages
		}
	}
	engine.Prepare(a.ctx, env, history, "turn-end")
	return nil
}

// Whether the newest message the model is sent is a summary carrying no request of the user, which the model would answer as one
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

// End of a turn with a reply about its context: shown as the turn's failure, or as a notice when the turn has nothing left to answer
func (a *Agent) ending(r *run, reply string) error {
	if reply == handoffSkipReply {
		a.tell(r, reply)
		return nil
	}
	return errors.New(reply)
}

// Messages the request carries as the engine picks them from the session's messages for the user's newest message. Those given when it
// picks none or what it picks is no list of messages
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
