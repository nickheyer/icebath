package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// microMaxFailures is the consecutive merge failure limit before skipping an exchange.
const microMaxFailures = 3

// microState tracks incremental rolling summarization state across turns.
type microState struct {
	cursor  int
	rolling string
	// Consecutive failure count and the cursor index where failures occurred.
	failures    int
	failedAt    int
	passes      int
	saved       int
	sincePasses int
	// UID of the sole summary message from which rolling was recovered, if any.
	recovered string
	// Active pass awaiting persistence settlement, or nil if none is pending.
	pending *microPass
	// Monotonic generation incremented when rolling state resets; in-flight passes from older epochs discard their writes.
	epoch uint64
}

// microPass stores rollback state and telemetry for an unpersisted micro-compaction pass.
type microPass struct {
	cursor, failures, failedAt int
	rolling, recovered         string
	undo                       bool
	outcome                    string
	messages, left             int
	before, after, exchange    int
	began                      time.Time
	model                      string
	since                      int
	stopped                    func() error
}

func (m *microState) resetCursor() {
	m.cursor, m.rolling, m.failures, m.failedAt, m.recovered = 0, "", 0, -1, ""
	m.epoch++
	if m.pending != nil {
		m.pending.undo = false
	}
}

// microMarker wraps summary in the standard rolling handoff delimiters.
func microMarker(summary string) string {
	return contexts.Handoff + "\n\n" + contexts.TaskHeading + "\n" + strings.TrimSpace(summary) + "\n\n" + contexts.EndMarker
}

// isMicroMarker reports whether m is an assistant rolling-summary marker.
func isMicroMarker(m *sessionsv1.Message) bool {
	return m.GetSummary() && isAssistant(m) && strings.HasPrefix(contexts.Text(m), contexts.Handoff+"\n\n"+contexts.TaskHeading)
}

// heldMarker reports whether m is fully represented by the current rolling summary (either a micro-marker or the sole recovered summary).
func (c *compressor) heldMarker(m *sessionsv1.Message) bool {
	if isMicroMarker(m) {
		return true
	}
	return c.micro.recovered != "" && m.GetUid() == c.micro.recovered && contexts.IsSummary(m) && contexts.Unwrap(m) == nil
}

// microMarkers returns all messages in messages represented by the rolling summary.
func (c *compressor) microMarkers(messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range messages {
		if c.heldMarker(m) {
			out = append(out, m)
		}
	}
	return out
}

// rollingFrom extracts the rolling summary body from a marker message.
func rollingFrom(text string) string {
	if strings.TrimSpace(text) == "" {
		return ""
	}
	body := text
	if i := strings.LastIndex(text, contexts.TaskHeading); i >= 0 {
		body = text[i+len(contexts.TaskHeading):]
	}
	if end := strings.Index(body, contexts.EndMarker); end >= 0 {
		body = body[:end]
	}
	return strings.TrimSpace(body)
}

// microCursor returns the next index to fold in [headEnd, tailStart), recovering rolling state from a surviving summary if needed.
func (c *compressor) microCursor(messages []*sessionsv1.Message, headEnd, tailStart int) int {
	if headEnd < c.micro.cursor && c.micro.cursor < tailStart {
		return c.micro.cursor
	}
	last := -1
	for i := headEnd; i < tailStart; i++ {
		if contexts.IsSummary(messages[i]) {
			last = i
		}
	}
	cursor := headEnd
	if last >= headEnd {
		cursor = last + 1
		if strings.TrimSpace(c.micro.rolling) == "" {
			if recovered := rollingFrom(contexts.Text(messages[last])); recovered != "" {
				c.micro.rolling, c.micro.recovered = recovered, messages[last].GetUid()
				log.Info().Msgf("Micro-compaction: recovered rolling summary from transcript (%d chars)", utf8.RuneCountInString(recovered))
			}
		}
	}
	c.micro.cursor = cursor
	return cursor
}

// oneExchange finds the next complete assistant+tool exchange starting at or after start within [start, tailStart).
func oneExchange(messages []*sessionsv1.Message, start, tailStart int) (int, int, bool) {
	limit := min(tailStart, len(messages))
	turn := func(i int, tool bool) bool {
		m := messages[i]
		return (isAssistant(m) || tool && isTool(m)) && !contexts.IsSummary(m)
	}
	i := start
	for i < limit && !turn(i, false) {
		i++
	}
	if i >= limit {
		return 0, 0, false
	}
	first := i
	for i++; i < limit && turn(i, true); i++ {
	}
	if i >= len(messages) || isAssistant(messages[i]) || isTool(messages[i]) {
		return 0, 0, false
	}
	return first, i, true
}

// nextExchange returns the next unfolded assistant+tool exchange within the compressible window.
func (c *compressor) nextExchange(messages []*sessionsv1.Message) (int, int, bool) {
	start := alignForward(messages, c.headSize(messages))
	end := c.tailCut(messages, start, c.tailBudget, false)
	if start >= end {
		return 0, 0, false
	}
	cursor := c.microCursor(messages, start, end)
	if cursor >= end {
		return 0, 0, false
	}
	return oneExchange(messages, cursor, end)
}

// microPrompt builds the summarization prompt that merges exchange into existing, using reference for language alignment.
func microPrompt(existing, exchange, reference string) []*sessionsv1.Message {
	block := existing
	if strings.TrimSpace(existing) == "" {
		block = "(No previous summary yet.)"
	}
	language := sectionTexts[false].language + "\n\n"
	if reference != "" {
		language = sectionTexts[true].language + "The user's latest message, for its language only:\n" + reference + "\n\n"
	}
	prompt := "You are a summarization agent creating a compact record of an " +
		"ongoing conversation.  You are given a running summary and the " +
		"next exchange from the conversation.  Merge the exchange's key " +
		"decisions, requirements, file paths, and open questions into the " +
		"summary.  Preserve the summary's structure.  Drop resolved details " +
		"that are no longer relevant.  Add new decisions, file paths, and " +
		"open questions.\n\n" + language +
		"NEVER include API keys, tokens, passwords, secrets, credentials, " +
		"or connection strings in the summary. Replace any that appear " +
		"with [REDACTED].\n\n" +
		"## Current Running Summary\n" + block + "\n\n" +
		"## Next Exchange to Merge\n" + exchange + "\n\n" +
		"Return ONLY the updated summary text, no preamble or explanation. " +
		"Do not include this instruction block in your output."
	return auxiliary.Prompt("You are a conversation summarization assistant.", prompt)
}

// merging snapshots under-lock inputs for an unlocked microMerge call.
type merging struct {
	existing, reference string
	maxSummary          int
	fallenBack          bool
	lastAuxModel        string
}

// microMerge invokes the summary model to fold exchange into ask.existing (or re-summarize on defrag), returning the updated summary and route.
// Caller must not hold c.mu.
func microMerge(ctx context.Context, env *contexts.Env, ask merging, exchange string, use []string) (string, provider.Route) {
	if env.Aux == nil {
		return "", provider.Route{}
	}
	temperature := 0.1
	// Redact both recovered rolling summaries and defrag inputs with the current profile rules.
	profile := profileOf(env)
	messages := microPrompt(masked(profile, ask.existing), masked(profile, exchange), ask.reference)
	answer, err := env.Aux.Ask(ctx, auxiliary.Request{Task: Task, Messages: messages, MaxTokens: min(1500, cmp.Or(ask.maxSummary, 1500)),
		Temperature: &temperature, Main: ask.fallenBack, Progress: env.Progress, Reading: env.Reading, DataUse: use})
	route := answer.Route
	if route.Model == "" {
		route = summaryRoute(ctx, env, ask.fallenBack, ask.lastAuxModel)
	}
	switch {
	case err != nil:
		log.Info().Msg("micro-summarization call failed: " + err.Error())
		return "", route
	case answer.Finish == "length":
		log.Warn().Msg("micro-summarization output hit the token cap (finish_reason=length); discarding partial summary")
		return "", route
	}
	// Strip reasoning blocks and redact secrets before persisting the rolling summary.
	content := strings.TrimSpace(masked(profile, transport.StripReasoning(strings.TrimSpace(answer.Text))))
	switch {
	case content == "":
		log.Info().Msg("micro-summarization returned empty content")
		return "", route
	case refused(content):
		log.Warn().Msg("micro-summarization returned refusal content; discarding unusable summary")
		return "", route
	}
	return content, route
}

// summaryRoute returns the route targeted by a summary call: main route if fallen back, or otherwise the auxiliary task route or lastAuxModel.
func summaryRoute(ctx context.Context, env *contexts.Env, fallenBack bool, lastAuxModel string) provider.Route {
	if fallenBack {
		return env.Route
	}
	if route, err := env.Aux.Route(ctx, Task); err == nil {
		return route
	}
	return provider.Route{Model: lastAuxModel}
}

// Finished runs one post-turn micro-compaction pass (either defragmenting an oversized rolling summary or folding the oldest exchange).
// Releases c.mu during the merge call and discards writes if an intervening compaction advances micro.epoch.
func (c *compressor) Finished(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message) (*contexts.Result, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.micro.pending = nil
	if !c.s.micro {
		return nil, nil
	}
	since := c.micro.sincePasses
	if c.s.microEvery > 1 {
		c.micro.sincePasses++
		if c.micro.sincePasses < c.s.microEvery {
			return nil, nil
		}
		c.micro.sincePasses = 0
	}
	if len(messages) < 4 {
		return nil, nil
	}
	start, end, found := c.nextExchange(messages)
	if !found {
		return nil, nil
	}
	c.micro.epoch++
	epoch := c.micro.epoch
	// Do not consume a cadence turn if the pass is interrupted by turn cancellation.
	stopped := func(err error) (*contexts.Result, error) {
		if c.s.microEvery > 1 && c.micro.sincePasses == 0 {
			c.micro.sincePasses = since
		}
		return nil, err
	}
	merge := func(ask merging, exchange string, use []string) (string, provider.Route) {
		c.mu.Unlock()
		defer c.mu.Lock()
		return microMerge(ctx, env, ask, exchange, use)
	}
	began := time.Now()
	before := c.messageTokens(messages)
	// Record telemetry immediately for passes that do not rewrite persisted messages.
	ended := func(method, outcome, failure string, exchange int, route provider.Route) *contexts.Result {
		c.microTelemetry(outcome, len(messages), len(messages), before, before, exchange, time.Since(began), route.Model)
		return &contexts.Result{Record: contexts.Record{Method: method, Failure: failure, Before: before, After: before, Messages: len(messages),
			Left: len(messages), AuxModel: route.Model, AuxProvider: route.Provider}}
	}
	// Defer telemetry until Settled reports whether the message rewrite persisted, enabling rollback on failure.
	stored := func(method, outcome string, pass *microPass, result []*sessionsv1.Message, exchange int, route provider.Route) *contexts.Result {
		pass.undo, pass.outcome, pass.messages, pass.left = true, outcome, len(messages), len(result)
		pass.before, pass.after, pass.exchange, pass.began, pass.model = before, c.messageTokens(result), exchange, began, route.Model
		pass.since, pass.stopped = since, ctx.Err
		c.micro.pending = pass
		return &contexts.Result{Messages: result, Record: contexts.Record{Method: method, Before: before, After: pass.after,
			Messages: len(messages), Left: len(result), AuxModel: route.Model, AuxProvider: route.Provider}}
	}
	// Discard results when micro.epoch advanced during the unlocked merge.
	stale := func(method string, route provider.Route) *contexts.Result {
		return ended(method, "stale_generation", "stale_generation", -1, route)
	}
	profile := profileOf(env)
	ask := merging{existing: c.micro.rolling, reference: languageReference(profile, messages), maxSummary: c.maxSummary,
		fallenBack: c.fallenBack, lastAuxModel: c.lastAuxModel}
	if c.textTokens(c.micro.rolling) >= c.s.microDefrag {
		old := c.micro.rolling
		pass := &microPass{cursor: c.micro.cursor, rolling: old, recovered: c.micro.recovered, failures: c.micro.failures,
			failedAt: c.micro.failedAt}
		// Pass the rolling summary itself as the input to condense with no prior summary.
		ask.existing = ""
		fresh, route := merge(ask, old, contexts.DataUse(c.microMarkers(messages)))
		// Propagate turn cancellation rather than counting it as a summary failure.
		if err := ctx.Err(); err != nil && fresh == "" {
			return stopped(err)
		}
		if c.micro.epoch != epoch {
			return stale("micro_defrag", route), nil
		}
		if fresh == "" {
			return ended("micro_defrag", "defrag_failed", "defrag_failed", -1, route), nil
		}
		c.micro.rolling = fresh
		result := slices.Clone(messages)
		rewritten := false
		// Update only the latest marker so resumed sessions recover the condensed summary.
		for i := len(result) - 1; i >= 0; i-- {
			if c.heldMarker(result[i]) {
				marker := contexts.Copy(result[i])
				marker.Text, marker.Sent, marker.Carriers = microMarker(fresh), "", nil
				rewritten = !proto.Equal(marker, result[i])
				result[i] = marker
				break
			}
		}
		log.Info().Msgf("Micro-compaction defrag: rolling summary re-summarized (%d -> %d chars)",
			utf8.RuneCountInString(old), utf8.RuneCountInString(fresh))
		c.micro.failures, c.micro.failedAt = 0, -1
		if !rewritten {
			return ended("micro_defrag", "defrag", "", -1, route), nil
		}
		return stored("micro_defrag", "defrag", pass, result, -1, route), nil
	}
	cumulative := strings.TrimSpace(c.micro.rolling) != ""
	exchange := strings.Join(records(profile, messages[start:end]), "\n\n")
	cost := c.textTokens(exchange)
	updated, route := merge(ask, exchange, contexts.DataUse(append(slices.Clone(messages[start:end]), c.microMarkers(messages)...)))
	if err := ctx.Err(); err != nil && updated == "" {
		return stopped(err)
	}
	if c.micro.epoch != epoch {
		return stale("micro_absorbed", route), nil
	}
	if updated == "" {
		failure := c.microFailure(start, end)
		return ended("micro_absorbed", failure, failure, cost, route), nil
	}
	// Reset consecutive failure counters on a successful merge regardless of persistence outcome.
	pass := &microPass{cursor: c.micro.cursor, rolling: c.micro.rolling, recovered: c.micro.recovered, failures: 0, failedAt: -1}
	c.micro.rolling = updated
	c.micro.cursor = end
	c.micro.failures, c.micro.failedAt = 0, -1
	result := c.splice(messages, start, end, cumulative)
	c.micro.cursor = start + 1
	for i := len(result) - 1; i >= 0; i-- {
		if result[i].GetSummary() {
			c.micro.cursor = i + 1
			break
		}
	}
	return stored("micro_absorbed", "absorbed", pass, result, cost, route), nil
}

// microSettled records telemetry for a pending micro-compaction pass and rolls back cursor/rolling state on commit failure.
func (c *compressor) microSettled(outcome contexts.Outcome) {
	pass := c.micro.pending
	c.micro.pending = nil
	if outcome.Stored {
		// Invalidate previous prompt token count since the persisted transcript changed.
		c.roughAfter = outcome.Size
		c.lastPrompt, c.lastCompletion = -1, 0
		c.awaitingReal = true
	}
	if pass == nil {
		return
	}
	took := time.Since(pass.began)
	if outcome.Stored {
		c.microTelemetry(pass.outcome, pass.messages, pass.left, pass.before, pass.after, pass.exchange, took, pass.model)
		return
	}
	switch {
	// Reset cursor on stale commits so the next pass recovers from the current persisted transcript.
	case outcome.Stale:
		c.micro.resetCursor()
	case pass.undo:
		c.micro.cursor, c.micro.rolling, c.micro.recovered = pass.cursor, pass.rolling, pass.recovered
		c.micro.failures, c.micro.failedAt = pass.failures, pass.failedAt
	}
	if pass.stopped != nil && pass.stopped() != nil && c.s.microEvery > 1 && c.micro.sincePasses == 0 {
		c.micro.sincePasses = pass.since
	}
	failure, exchange := "summarize_failed", pass.exchange
	switch {
	case outcome.Stale:
		failure, exchange = "stale_generation", -1
	case pass.outcome == "defrag":
		failure = "defrag_failed"
	}
	c.microTelemetry(failure, pass.messages, pass.messages, pass.before, pass.before, exchange, took, pass.model)
}

// microFailure records a consecutive merge failure at start and advances the cursor past the exchange once microMaxFailures is reached.
func (c *compressor) microFailure(start, end int) string {
	if start == c.micro.failedAt {
		c.micro.failures++
	} else {
		c.micro.failures = 1
	}
	c.micro.failedAt = start
	if c.micro.failures < microMaxFailures {
		return "summarize_failed"
	}
	log.Info().Msgf("Micro-compaction: skipping exchange at cursor %d after %d consecutive failures", start, c.micro.failures)
	c.micro.cursor = end
	c.micro.failures, c.micro.failedAt = 0, -1
	return "exchange_skipped"
}

// splice replaces messages[start:end) with a rolling-summary marker, dropping superseded markers and merging adjacent plain user messages.
func (c *compressor) splice(messages []*sessionsv1.Message, start, end int, supersede bool) []*sessionsv1.Message {
	if strings.TrimSpace(c.micro.rolling) == "" {
		return messages
	}
	// Propagate data-use labels from absorbed exchanges and prior markers.
	marker := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: microMarker(c.micro.rolling), Summary: true, ModelOnly: true,
		DataUse: contexts.DataUse(append(slices.Clone(messages[start:end]), c.microMarkers(messages)...))}
	for _, m := range messages[start:end] {
		marker.Absorbed = append(marker.Absorbed, m.GetUid())
	}
	result := append(append(append([]*sessionsv1.Message{}, messages[:start]...), marker), messages[end:]...)
	if !supersede {
		return result
	}
	// Drop earlier markers only when superseded by the current rolling summary.
	var markers []int
	for i, m := range result {
		if c.heldMarker(m) {
			markers = append(markers, i)
		}
	}
	if len(markers) <= 1 {
		return result
	}
	stale := map[int]bool{}
	for _, i := range markers[:len(markers)-1] {
		stale[i] = true
	}
	var kept []*sessionsv1.Message
	for i, m := range result {
		if !stale[i] {
			kept = append(kept, m)
		}
	}
	return mergeUsers(kept)
}

// mergeUsers merges consecutive plain user messages left adjacent after marker removal, preserving absorbed UIDs, IDs, and merged counts.
func mergeUsers(messages []*sessionsv1.Message) []*sessionsv1.Message {
	plain := func(m *sessionsv1.Message) bool {
		return m != nil && isUser(m) && !m.GetSummary() && len(m.GetMedia()) == 0
	}
	var out []*sessionsv1.Message
	// Track whether out[i] remains a verbatim replay of stored messages without unstored text edits.
	var replays []bool
	for _, m := range messages {
		if len(out) == 0 || !plain(m) || !plain(out[len(out)-1]) {
			out, replays = append(out, m), append(replays, m.GetId() > 0)
			continue
		}
		last := len(out) - 1
		previous := out[last]
		var parts []string
		for _, s := range []string{contexts.Text(previous), contexts.Text(m)} {
			if s != "" {
				parts = append(parts, s)
			}
		}
		joined := contexts.Rewritten(previous, strings.Join(parts, "\n\n"))
		joined.ModelOnly = true
		for _, uid := range append([]string{m.GetUid()}, m.GetAbsorbed()...) {
			if uid != "" && uid != joined.GetUid() && !slices.Contains(joined.Absorbed, uid) {
				joined.Absorbed = append(joined.Absorbed, uid)
			}
		}
		// Reset Merged count to 0 if an unstored message modified the merged text.
		if (replays[last] || previous.GetMerged() > 0) && m.GetId() > 0 {
			joined.Merged = max(previous.GetMerged(), 1) + 1
		} else {
			joined.Merged = 0
		}
		replays[last] = replays[last] && contexts.Text(joined) == contexts.Text(previous)
		absorb(joined, m)
		out[last] = joined
	}
	return out
}

// microTelemetry emits a content-free JSON log line for a micro-compaction pass.
func (c *compressor) microTelemetry(outcome string, messagesBefore, messagesAfter, tokensBefore, tokensAfter, exchange int, took time.Duration,
	model string) {
	c.micro.saved -= tokensAfter - tokensBefore
	c.micro.passes++
	var occupancy, exchanged any
	if c.threshold > 0 {
		occupancy = math.Round(float64(tokensAfter)/float64(c.threshold)*1000) / 10
	}
	if exchange >= 0 {
		exchanged = exchange
	}
	line, _ := json.Marshal(map[string]any{
		"event": "micro_compaction", "session_id": c.session, "outcome": outcome, "messages_before": messagesBefore, "messages_after": messagesAfter,
		"tokens_before": tokensBefore, "tokens_after": tokensAfter, "tokens_delta": tokensAfter - tokensBefore, "exchange_tokens": exchanged,
		"rolling_summary_tokens": c.textTokens(c.micro.rolling), "cursor": c.micro.cursor, "passes_total": c.micro.passes,
		"tokens_saved_total": c.micro.saved, "duration_ms": took.Milliseconds(), "threshold_tokens": c.threshold, "context_limit": c.window,
		"occupancy_pct": occupancy, "main_model": c.route.Model, "aux_model": cmp.Or(model, c.lastAuxModel),
	})
	log.Info().Msg("micro compaction telemetry: " + string(line))
}
