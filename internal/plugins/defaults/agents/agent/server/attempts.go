package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Triggers of a compression as its record names them, where the agent names them otherwise
var attemptTriggers = map[string]string{"preflight": "turn_start_threshold", cleanupTrigger: "gateway_hygiene"}

// Classes that only restate how an attempt ended, which the engine's record names more closely: a summary that changed nothing, and one
// that failed. The engine's own class of the attempt stays in its record over them
var genericAborts = map[string]bool{"no_progress": true, "summary_generation_aborted": true}

// Fields of an attempt record that describe what the attempt would have stored, left out of one that stored nothing
var candidateEffect = []string{"messages_after", "tokens_after", "tokens_reclaimed", "items_dropped"}

// One attempt to compress a session's messages, from the moment compress takes it up, as its record names it
type attemptLog struct {
	started time.Time
	// The attempt's own id until the engine names the one it summarized under, its trigger as the record names it, why the provider refused
	// the request it makes room for, and the main model with its window and the request's size as last measured
	seed contexts.Record
	// Session the attempt began in
	session string
	manual  bool
	focus   bool
	// hooks.RouteOwn, or hooks.RouteHeld for a route whose provider keeps the conversation itself
	route string
	// Tokens each picture costs as the provider's usage taught when the attempt began, else the default, which the stored effect is
	// measured with
	image int
	// What the reasoning of the stored messages replays on the run's wire, which the stored effect is measured with as every other record
	// of a rewrite measures it
	replay replays
	// Engine the attempt runs on, whose trigger and count of summaries its record carries. nil for none
	engine contexts.Engine
	// The attempt's record was logged, so the exit that raised after it logs none
	logged bool
}

// How one attempt ended, for its record
type attemptEnd struct {
	// committed, aborted, blocked or skipped; how its result was stored (not_applicable, in_place_committed, rotated_committed,
	// failed_not_indexed or aborted); and why it was not stored, empty when the engine's own class of it stands
	status, split, failure string
	// What the engine came to, nil when it never ran or was given up
	result *contexts.Result
	// The messages before and after an attempt that rewrote what the model reads next, nil for one that did not
	before, after []*sessionsv1.Message
	// Whether the attempt rewrote what the model reads next, nil where that was never in question
	rewritten *bool
	// Time it spent storing its result, nil when it never began to
	commit *time.Duration
	// Holder of the lock another compression held the session with, empty when none was read
	holder string
}

// beginAttempt opens the record of one attempt to compress the session the env names, as compress takes it up
func (a *Agent) beginAttempt(env *contexts.Env, engine contexts.Engine, ask compressing) *attemptLog {
	route := hooks.RouteOwn
	if a.transports.Holds(env.Route) {
		route = hooks.RouteHeld
	}
	return newAttempt(env, engine, ask, route)
}

func newAttempt(env *contexts.Env, engine contexts.Engine, ask compressing, route string) *attemptLog {
	trigger := cmp.Or(attemptTriggers[ask.trigger], ask.trigger)
	if trigger == "" {
		trigger = "auto"
		if ask.force {
			trigger = "manual"
		}
	}
	return &attemptLog{started: time.Now(), session: env.Session, manual: ask.force, focus: strings.TrimSpace(ask.focus) != "", route: route,
		image: env.Image.Tokens(), engine: engine, seed: contexts.Record{Attempt: strs.Random(16), Trigger: trigger, Overflow: ask.overflow, MainProvider: env.Route.Provider,
			MainModel: env.Route.Model, Window: env.Window, Estimated: ask.tokens}}
}

// again starts the record of the next try within the same compression, such as a retry on another route after one was given up: a new id
// and start, and nothing logged of it yet
func (att *attemptLog) again() {
	att.seed.Attempt, att.started, att.logged = strs.Random(16), time.Now(), false
}

// The content free record of the attempt as the log line and its event carry it: the seed, the engine's own record of the attempt when it
// ran, how it ended, and for one that rewrote what the model reads next, what it stored, measured roughly like what it replaced. threshold
// is the engine's trigger, 0 when not known
func (att *attemptLog) record(end attemptEnd, threshold int) map[string]any {
	seed := att.seed
	payload := map[string]any{"event": "compression_attempt", "route": att.route, "attempt_id": seed.Attempt, "session_id": att.session,
		"trigger_source": seed.Trigger, "overflow_reason": nullable(seed.Overflow), "manual": att.manual, "main_provider": seed.MainProvider,
		"main_model": seed.MainModel, "main_context_limit": nonZero(seed.Window), "current_estimated_tokens": nonZero(seed.Estimated),
		"effective_threshold": nonZero(threshold), "method": "none", "commit_status": end.status, "split_status": end.split,
		"failure_class": nil, "total_duration_ms": max(time.Since(att.started).Milliseconds(), 0), "chunking": false, "chunk_count": 0,
		"fallback_used": false, "has_focus_topic": att.focus, "prellm_skip_count": 0}
	if end.holder != "" {
		payload["holder"] = end.holder
	}
	own := ""
	if result := end.result; result != nil {
		rec := result.Record
		own = rec.Failure
		payload["attempt_id"] = cmp.Or(rec.Attempt, seed.Attempt)
		payload["overflow_reason"] = nullable(cmp.Or(seed.Overflow, rec.Overflow))
		payload["main_provider"] = cmp.Or(rec.MainProvider, seed.MainProvider)
		payload["main_model"] = cmp.Or(rec.MainModel, seed.MainModel)
		payload["main_context_limit"] = nonZero(cmp.Or(rec.Window, seed.Window))
		payload["current_estimated_tokens"] = nonZero(cmp.Or(rec.Estimated, seed.Estimated))
		payload["effective_threshold"] = nonZero(cmp.Or(rec.Threshold, threshold))
		if rec.Head > 0 || rec.Middle > 0 || rec.Tail > 0 {
			payload["protected_head_tokens"], payload["middle_window_tokens"], payload["protected_tail_tokens"] = rec.Head, rec.Middle, rec.Tail
		}
		payload["prellm_skip_count"] = rec.Skips
		payload["aux_provider"], payload["aux_model"] = rec.AuxProvider, rec.AuxModel
		payload["aux_prompt_tokens"], payload["aux_output_reservation"] = nonZero(rec.AuxPrompt), nonZero(rec.AuxReserve)
		payload["effective_aux_context"], payload["fit_margin"] = nonZero(rec.AuxWindow), nil
		if rec.AuxWindow > 0 && rec.AuxPrompt > 0 {
			payload["fit_margin"] = rec.FitMargin
		}
		payload["aux_call_duration_ms"], payload["queue_wait_ms"] = millisOf(rec.AuxCall), millisOf(rec.QueueWait)
		payload["prompt_build_ms"], payload["time_to_first_progress_ms"] = millisOf(rec.PromptBuild), millisOf(rec.FirstProgress)
		payload["summary_generation_ms"], payload["commit_ms"] = millisOf(rec.Generation), millisOf(rec.Commit)
		payload["fallback_used"] = rec.Fallback || result.Fallback || result.AuxModel != ""
		// The record of an attempt the engine ran holds every key of the summary's figures, null for one it did not reach
		for _, key := range []string{"protected_head_tokens", "middle_window_tokens", "protected_tail_tokens", "summary_input_chars",
			"summary_input_sampled_chars", "summary_input_omitted_chars", "summary_input_record_count", "summary_input_sampled_record_count",
			"summary_input_elided_record_count", "messages_before", "messages_after", "tokens_before", "tokens_after", "tokens_reclaimed",
			"token_count_method", "tool_results_pruned", "reasoning_items_pruned"} {
			if _, set := payload[key]; !set {
				payload[key] = nil
			}
		}
		if rec.Input > 0 || rec.Records > 0 {
			payload["summary_input_chars"], payload["summary_input_sampled_chars"] = rec.Input, rec.Sampled
			payload["summary_input_omitted_chars"], payload["summary_input_record_count"] = rec.Omitted, rec.Records
			payload["summary_input_sampled_record_count"], payload["summary_input_elided_record_count"] = rec.SampledRecords, rec.Elided
		}
		payload["method"] = cmp.Or(rec.Method, "none")
		payload["items_dropped"] = cmp.Or(rec.Dropped, result.Dropped)
		// What the summary would store, measured roughly, once it made one: the messages it read and kept, and what it pruned on the way
		if rec.Method != "" && rec.Method != "none" {
			payload["messages_before"], payload["messages_after"] = rec.Messages, rec.Left
			payload["tokens_before"], payload["token_count_method"] = rec.Before, "estimate_rough"
			payload["tokens_after"], payload["tokens_reclaimed"] = rec.After, rec.Before-rec.After
			payload["tool_results_pruned"], payload["reasoning_items_pruned"] = result.Pruned, rec.Reasoning
		}
		payload["has_focus_topic"] = rec.Focus || att.focus
		payload["prepared_summary"] = rec.Prepared
	}
	switch {
	case end.failure != "" && !(genericAborts[end.failure] && own != ""):
		payload["failure_class"] = end.failure
	case own != "":
		payload["failure_class"] = own
	}
	rewritten := end.rewritten != nil && *end.rewritten
	if end.rewritten != nil {
		payload["history_rewritten"] = rewritten
	}
	switch {
	case (end.status == "committed" || rewritten) && end.before != nil:
		// The committed effect replaces the engine's figures with the transcript that was stored
		before, after := contexts.Estimate(end.before, att.image, att.replay.of(end.before)), contexts.Estimate(end.after, att.image,
			att.replay.of(end.after))
		payload["messages_before"], payload["messages_after"] = len(end.before), len(end.after)
		payload["tokens_before"], payload["tokens_after"], payload["tokens_reclaimed"] = before, after, before-after
		payload["token_count_method"] = "estimate_rough"
	case end.status != "committed" && !rewritten:
		for _, key := range candidateEffect {
			delete(payload, key)
		}
	}
	if end.commit != nil {
		payload["commit_ms"] = max(end.commit.Milliseconds(), 0)
	}
	return payload
}

// logAttempt writes the record of one attempt to compress the session to the log and publishes it as the record of a summary, or of a
// compaction the provider runs for a route whose provider keeps the conversation
func (a *Agent) logAttempt(ctx context.Context, r *run, settings *config.Config, att *attemptLog, end attemptEnd) {
	threshold, count := 0, -1
	if att.engine != nil {
		status := att.engine.Status()
		threshold, count = status.Threshold, status.Compressions
	}
	att.replay = r.pricing().replay
	payload := att.record(end, threshold)
	att.logged = true
	if encoded, err := json.Marshal(payload); err == nil {
		log.Info().Msg("context compression attempt telemetry: " + string(encoded))
	} else {
		log.Debug().Err(err).Str("session", att.session).Msg("The record of a compression attempt could not be written")
	}
	a.publish(ctx, r, settings, hooks.AttemptRecord(payload, count), r.sessionID())
}

// logBypassed records an attempt that ended before the engine ran: the session was held by another compression, the engine's gate held it
// off, or another path had already moved the session on
func (a *Agent) logBypassed(ctx context.Context, r *run, settings *config.Config, att *attemptLog, status, split, failure string) {
	a.logAttempt(ctx, r, settings, att, attemptEnd{status: status, split: split, failure: failure})
}

// logRaised records an attempt that ended on an error before it logged its record: the user's stop, the summary lock's end, or a failure
// of the store or the engine, named by its type alone. The engine is not asked for its figures, as a summary given up on a stop may still
// hold it
func (a *Agent) logRaised(ctx context.Context, r *run, settings *config.Config, att *attemptLog, parent context.Context, err error, split string) {
	if att.logged || err == nil {
		return
	}
	raised := *att
	raised.engine = nil
	a.logAttempt(ctx, r, settings, &raised, attemptEnd{status: "aborted", split: split, failure: raisedClass(parent, err)})
	att.logged = true
}

// The class of an attempt that ended on an error: the run's own stop, the end of the context the summary ran under, or the type of what failed
func raisedClass(parent context.Context, err error) string {
	switch {
	case parent.Err() != nil:
		return "explicit_interrupt"
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return "commit_fence_cancelled"
	}
	return fmt.Sprintf("exception:%T", err)
}

// logHeld records a compaction the user asked of a route whose provider keeps the conversation itself, begun at began, as end says it
// ended. The provider's own compaction is the method of a committed one
func (a *Agent) logHeld(ctx context.Context, r *run, settings *config.Config, route provider.Route, began time.Time, end attemptEnd) {
	att := newAttempt(&contexts.Env{Session: r.sessionID(), Route: route, Window: a.window(ctx, settings, route), Image: &r.cx.image}, nil,
		compressing{trigger: "manual", force: true}, hooks.RouteHeld)
	att.started = began
	end.split = "not_applicable"
	payload := att.record(end, 0)
	if end.status == "committed" {
		payload["method"] = "provider"
	}
	if encoded, failure := json.Marshal(payload); failure == nil {
		log.Info().Msg("context compression attempt telemetry: " + string(encoded))
	}
	a.publish(ctx, r, settings, hooks.AttemptRecord(payload, -1), r.sessionID())
}

// logLeft records an automatic compression the size of a step calls for on a route whose provider keeps the conversation itself, which
// is left to the provider's own compaction (upstream's codex_auto_native exit). trigger is preflight for the turn's first step and pre_api
// for the others. Nothing is recorded below the trigger the settings set
func (a *Agent) logLeft(ctx context.Context, r *run, settings *config.Config, route provider.Route, window, tokens int, trigger string) {
	if window <= 0 || !settings.GetBool(contextsconfig.Enabled) {
		return
	}
	at := int(cast.ToFloat64(settings.Get(contextsconfig.Threshold)) * float64(window))
	if n := settings.GetInt(contextsconfig.ThresholdTokens); n > 0 {
		at = min(n, window)
	}
	if tokens < at {
		return
	}
	att := newAttempt(&contexts.Env{Session: r.sessionID(), Route: route, Window: window}, nil, compressing{trigger: trigger, tokens: tokens},
		hooks.RouteHeld)
	payload := att.record(attemptEnd{status: "skipped", split: "not_applicable", failure: "provider_native_compaction"}, at)
	if encoded, err := json.Marshal(payload); err == nil {
		log.Info().Msg("context compression attempt telemetry: " + string(encoded))
	}
	a.publish(ctx, r, settings, hooks.AttemptRecord(payload, -1), r.sessionID())
}

// How a compaction a route's provider ran on the conversation it keeps ended: committed when the provider compacted it, skipped when it
// kept nothing of the session yet, aborted when the run stopped, failed when the provider refused
func heldEnd(ctx context.Context, done transport.Compaction, err error) attemptEnd {
	switch {
	case err != nil && ctx.Err() != nil:
		return attemptEnd{status: "aborted", failure: "explicit_interrupt"}
	case err != nil:
		return attemptEnd{status: "failed", failure: "provider_compaction_failed"}
	case done.Skipped:
		return attemptEnd{status: "skipped", failure: "provider_no_thread"}
	}
	return attemptEnd{status: "committed"}
}

// blockedClass is the class of an attempt the engine's gate held off: the guard's name before any figure, unknown for a gate that named
// none
func blockedClass(reason string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(reason), ":")
	return "blocked:" + cmp.Or(name, "unknown")
}

// publish tells the hooks of one record of an attempt to rewrite a session's history: the post_compaction event of one that rewrote what the
// model reads next, with live as the session that holds the history now, and the record itself as a mark, whatever came of it. A
// background review rewrites only a copy of its own, so its records are told to no one
func (a *Agent) publish(ctx context.Context, r *run, settings *config.Config, record map[string]any, live string) {
	if record == nil || forkContext(ctx) != "" {
		return
	}
	session, _ := record["session_id"].(string)
	if session == "" {
		session = r.sessionID()
		record["session_id"] = session
	}
	ctx = context.WithoutCancel(ctx)
	name := hooks.MarkName(record)
	if name == hooks.MarkCompaction {
		a.hooks.Fire(ctx, settings, hooks.Compacted{Session: cmp.Or(live, r.sessionID())}.From(record))
	}
	a.hooks.Fire(ctx, settings, hooks.CompactionMark{Session: session, Turn: hooks.TurnOf(ctx).Session, Name: name, Record: record})
}

// The overflow reason a compression records for a refusal of the request's size: the provider's reason when it named one of the size,
// otherwise the one the recovery took it for
func overflowReason(failure error, taken provider.Reason) string {
	if apiErr, ok := errors.AsType[*provider.APIError](failure); ok {
		switch apiErr.Reason {
		case provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge, provider.ReasonLongContextTier:
			return string(apiErr.Reason)
		}
	}
	return string(taken)
}

// A whole number as a record holds it, null for none
func nonZero(n int) any {
	if n <= 0 {
		return nil
	}
	return n
}

// A time in milliseconds as a record holds it, null for none
func millisOf(d time.Duration) any {
	if d <= 0 {
		return nil
	}
	return d.Milliseconds()
}
