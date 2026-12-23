package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// attemptTrigger returns the telemetry name of an internal compaction trigger name, or "" for a name that keeps its own.
func attemptTrigger(name string) string {
	switch name {
	case "preflight":
		return "turn_start_threshold"
	case cleanupTrigger:
		return "gateway_hygiene"
	}
	return ""
}

// genericAborts lists fallback failure classes overridden by more specific engine classifications.
var genericAborts = []string{"no_progress", "summary_generation_aborted"}

// candidateEffect lists telemetry payload fields omitted when no history rewrite occurred.
var candidateEffect = []string{"messages_after", "tokens_after", "tokens_reclaimed", "items_dropped"}

// attemptLog tracks telemetry state for a single context compaction attempt.
type attemptLog struct {
	started time.Time
	// Seed record containing initial attempt ID, trigger, overflow reason, and model context limits.
	seed contexts.Record
	// Target session ID.
	session string
	manual  bool
	focus   bool
	// hooks.RouteOwn, or hooks.RouteHeld for provider-managed threads.
	route string
	// Image token cost used for size estimates.
	image int
	// Reasoning replay mode used for size estimates.
	replay replays
	// Context engine for the attempt (nil if none).
	engine contexts.Engine
	// True after the attempt telemetry has been emitted.
	logged bool
}

// attemptEnd captures the compaction attempt outcome and before/after messages.
type attemptEnd struct {
	// Outcome status, split status, and optional failure class override.
	status, split, failure string
	// Engine result, or nil if the attempt did not run or failed.
	result *contexts.Result
	// Messages before and after compaction when history was rewritten.
	before, after []*sessionsv1.Message
	// Whether history was rewritten (nil if not applicable).
	rewritten *bool
	// Duration spent committing the compaction result.
	commit *time.Duration
	// Holder of a conflicting compaction lock, if any.
	holder string
}

// beginAttempt creates an attemptLog for a compaction attempt.
func (a *Agent) beginAttempt(env *contexts.Env, engine contexts.Engine, ask compressing) *attemptLog {
	route := hooks.RouteOwn
	if a.transports.Holds(env.Route) {
		route = hooks.RouteHeld
	}
	return newAttempt(env, engine, ask, route)
}

func newAttempt(env *contexts.Env, engine contexts.Engine, ask compressing, route string) *attemptLog {
	trigger := cmp.Or(attemptTrigger(ask.trigger), ask.trigger)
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

// again resets attempt ID, start time, and logged flag for a retry within the same compaction.
func (att *attemptLog) again() {
	att.seed.Attempt, att.started, att.logged = strs.Random(16), time.Now(), false
}

// record builds the content-free telemetry payload for the compaction attempt.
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
		// Ensure summary telemetry fields exist as null when the engine ran.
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
		// Populate rough pre-commit summary metrics when a summary method ran.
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
	case end.failure != "" && !(slices.Contains(genericAborts, end.failure) && own != ""):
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
		// Replace pre-commit estimates with actual committed transcript counts.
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

// logAttempt logs the compaction attempt telemetry and fires compaction hooks.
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
		log.Debug().Err(err).Str("session", att.session).Msg("Could not serialize compression attempt telemetry")
	}
	a.publish(ctx, r, settings, hooks.AttemptRecord(payload, count), r.sessionID())
}

// logBypassed records a compaction attempt skipped or blocked before invoking the engine.
func (a *Agent) logBypassed(ctx context.Context, r *run, settings *config.Config, att *attemptLog, status, split, failure string) {
	a.logAttempt(ctx, r, settings, att, attemptEnd{status: status, split: split, failure: failure})
}

// logRaised logs an attempt aborted by error before normal telemetry emission, omitting engine state.
func (a *Agent) logRaised(ctx context.Context, r *run, settings *config.Config, att *attemptLog, parent context.Context, err error, split string) {
	if att.logged || err == nil {
		return
	}
	raised := *att
	raised.engine = nil
	a.logAttempt(ctx, r, settings, &raised, attemptEnd{status: "aborted", split: split, failure: raisedClass(parent, err)})
	att.logged = true
}

// raisedClass classifies an attempt error as interrupt, cancelled commit fence, or typed exception.
func raisedClass(parent context.Context, err error) string {
	switch {
	case parent.Err() != nil:
		return "explicit_interrupt"
	case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return "commit_fence_cancelled"
	}
	return fmt.Sprintf("exception:%T", err)
}

// logHeld logs telemetry for a manual compaction on a provider-managed thread.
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

// logLeft logs skipped automatic compaction telemetry on provider-managed threads above threshold.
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

// heldEnd converts a provider-managed compaction result into an attemptEnd.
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

// blockedClass extracts the guard name from a compaction lock reason.
func blockedClass(reason string) string {
	name, _, _ := strings.Cut(strings.TrimSpace(reason), ":")
	return "blocked:" + cmp.Or(name, "unknown")
}

// publish fires post_compaction and compaction mark hooks unless running inside a background fork.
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

// overflowReason returns the provider API overflow reason if present, otherwise the recovery reason.
func overflowReason(failure error, taken provider.Reason) string {
	if apiErr, ok := errors.AsType[*provider.APIError](failure); ok {
		switch apiErr.Reason {
		case provider.ReasonContextOverflow, provider.ReasonPayloadTooLarge, provider.ReasonLongContextTier:
			return string(apiErr.Reason)
		}
	}
	return string(taken)
}

// nonZero returns n if positive, or nil for JSON null.
func nonZero(n int) any {
	if n <= 0 {
		return nil
	}
	return n
}

// millisOf returns positive durations in milliseconds, or nil for JSON null.
func millisOf(d time.Duration) any {
	if d <= 0 {
		return nil
	}
	return d.Milliseconds()
}
