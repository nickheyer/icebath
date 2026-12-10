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

// Failed merges of one exchange after which it is skipped
const microMaxFailures = 3

// Rolling summary the oldest exchanges are folded into one at a time, with where folding stands
type microState struct {
	cursor  int
	rolling string
	// Failures in a row at the cursor they happened at
	failures    int
	failedAt    int
	passes      int
	saved       int
	sincePasses int
	// Uid of the summary alone the rolling summary was read back from, which it then holds all of. Empty for none
	recovered string
	// Pass whose rewrite the agent stores now, nil when none waits
	pending *microPass
	// Generation of the folding, which each pass claims and every start of the folding over moves on. A pass whose generation moved on
	// while its merge ran writes nothing
	epoch uint64
}

// A pass whose rewrite waits on its store: the cursor, rolling summary, the summary it was read back from and failures from before it, put
// back when the store fails unless a summary started the folding over meanwhile, and the figures it reports once the store ended. since is
// the cadence count before the pass and stopped the end of the turn it ran in, so a rewrite the turn's stop kept from its store counts no
// turn of the cadence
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

// Text of the marker that stands in for the folded exchanges
func microMarker(summary string) string {
	return contexts.Handoff + "\n\n" + contexts.TaskHeading + "\n" + strings.TrimSpace(summary) + "\n\n" + contexts.EndMarker
}

// Whether a message is the marker of a rolling summary
func isMicroMarker(m *sessionsv1.Message) bool {
	return m.GetSummary() && isAssistant(m) && strings.HasPrefix(contexts.Text(m), contexts.Handoff+"\n\n"+contexts.TaskHeading)
}

// Whether the rolling summary holds all a message says: a marker of the rolling summary, or the summary alone it was read back from
func (c *compressor) heldMarker(m *sessionsv1.Message) bool {
	if isMicroMarker(m) {
		return true
	}
	return c.micro.recovered != "" && m.GetUid() == c.micro.recovered && contexts.IsSummary(m) && contexts.Unwrap(m) == nil
}

// Markers the rolling summary holds all of among the messages
func (c *compressor) microMarkers(messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range messages {
		if c.heldMarker(m) {
			out = append(out, m)
		}
	}
	return out
}

// Rolling summary read back from a marker's text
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

// First index of the window still to fold, the rolling summary read back from a marker that survived when it was lost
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

// Next whole exchange from the start, a reply and its tool rounds closed by a message of another role. false when none is whole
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

// Next exchange of the compressible window not folded yet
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

// Prompt that merges one exchange into the rolling summary. An exchange holds no message of the user, so the user's newest message, when
// there is one, rides along for the language the summary is written in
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

// What a merge of the rolling summary is asked with, taken under the lock before it is let go for the call: the rolling summary it builds
// on, empty for a defrag that hands the rolling summary in as its exchange, the user's newest message for the language, the most the summary
// may take, and the summarising model as the engine holds it
type merging struct {
	existing, reference string
	maxSummary          int
	fallenBack          bool
	lastAuxModel        string
}

// Rolling summary with one exchange merged in by the summarising model, empty for any answer that can't serve, and the route of the model
// that answered, or of the one the call went to when none answered. use is the data use of the rows the exchange and the rolling summary
// hold. Called without the lock
func microMerge(ctx context.Context, env *contexts.Env, ask merging, exchange string, use []string) (string, provider.Route) {
	if env.Aux == nil {
		return "", provider.Route{}
	}
	temperature := 0.1
	// A rolling summary read back from the transcript, and one a defrag hands in as its exchange, are masked as the profile masks now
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
		log.Warn().Msg("micro-summarization output hit the token cap (finish_reason=length) — discarding partial summary")
		return "", route
	}
	// The rolling summary is told to the model long after the exchanges it replaced, so it never keeps reasoning blocks or a secret
	content := strings.TrimSpace(masked(profile, transport.StripReasoning(strings.TrimSpace(answer.Text))))
	switch {
	case content == "":
		log.Info().Msg("micro-summarization returned empty content")
		return "", route
	case refused(content):
		log.Warn().Msg("micro-summarization returned refusal content — discarding unusable summary")
		return "", route
	}
	return content, route
}

// Route a summary call goes to first: the main model's while it stands in for the summarising model, the one the summary task sets
// otherwise, the summarising model that answered last when that can't be told
func summaryRoute(ctx context.Context, env *contexts.Env, fallenBack bool, lastAuxModel string) provider.Route {
	if fallenBack {
		return env.Route
	}
	if route, err := env.Aux.Route(ctx, Task); err == nil {
		return route
	}
	return provider.Route{Model: lastAuxModel}
}

// Folds the oldest exchange still unfolded into the rolling summary after a turn, or summarises the rolling summary again once it grew;
// nil when the turn left nothing to do, a result without messages when the pass changed no stored message, its record naming any failure.
// The pass claims the folding and lets go of the lock for its merge; a compaction or a later pass that moved the folding on meanwhile leaves
// the pass to end as a stale generation that writes nothing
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
	// A merge the turn's stop cut short counts no turn of the cadence, so the next turn runs the pass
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
	// A pass that changes no stored message ends here and reports at once, below zero for an exchange naming none
	ended := func(method, outcome, failure string, exchange int, route provider.Route) *contexts.Result {
		c.microTelemetry(outcome, len(messages), len(messages), before, before, exchange, time.Since(began), route.Model)
		return &contexts.Result{Record: contexts.Record{Method: method, Failure: failure, Before: before, After: before, Messages: len(messages),
			Left: len(messages), AuxModel: route.Model, AuxProvider: route.Provider}}
	}
	// A pass whose rewrite the agent stores reports once it is told how the store ended, and puts back what was before it when it failed
	stored := func(method, outcome string, pass *microPass, result []*sessionsv1.Message, exchange int, route provider.Route) *contexts.Result {
		pass.undo, pass.outcome, pass.messages, pass.left = true, outcome, len(messages), len(result)
		pass.before, pass.after, pass.exchange, pass.began, pass.model = before, c.messageTokens(result), exchange, began, route.Model
		pass.since, pass.stopped = since, ctx.Err
		c.micro.pending = pass
		return &contexts.Result{Messages: result, Record: contexts.Record{Method: method, Before: before, After: pass.after,
			Messages: len(messages), Left: len(result), AuxModel: route.Model, AuxProvider: route.Provider}}
	}
	// A pass whose folding moved on while its merge ran ends as a stale generation, and its merge counts nowhere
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
		// The rolling summary goes in as the exchange to summarize again, on no summary of its own
		ask.existing = ""
		fresh, route := merge(ask, old, contexts.DataUse(c.microMarkers(messages)))
		// A stop of the turn is no failure of the summary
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
		// Only the newest marker is written again, the one a resumed session reads the rolling summary back from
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
	// The failures in a row start over with the merge whether or not its rewrite is stored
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

// Ends the pass whose rewrite waited on its store: a stored one reports, and one whose store failed puts back the cursor, the rolling
// summary and the failures from before it, unless a summary started the folding over meanwhile, and reports the failure. The history it
// was read from is then the one stored, so the next pass starts from it
func (c *compressor) microSettled(outcome contexts.Outcome) {
	pass := c.micro.pending
	c.micro.pending = nil
	if outcome.Stored {
		// The provider's count of the request before the pass no longer measures what is stored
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
	// The session moved on past the history the pass read, which a compaction stored elsewhere before the pass took the lock may have
	// rewritten, so where folding stands is read back from the transcript stored now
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

// Counts a failed merge at the cursor, skipping the exchange after too many in a row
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

// Exchange replaced by the marker of the rolling summary, older markers it supersedes dropped and the messages of the user that drop left
// side by side merged
func (c *compressor) splice(messages []*sessionsv1.Message, start, end int, supersede bool) []*sessionsv1.Message {
	if strings.TrimSpace(c.micro.rolling) == "" {
		return messages
	}
	// The marker carries the data use of the rows it absorbs, the earlier markers it builds on among them
	marker := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: microMarker(c.micro.rolling), Summary: true, ModelOnly: true,
		DataUse: contexts.DataUse(append(slices.Clone(messages[start:end]), c.microMarkers(messages)...))}
	for _, m := range messages[start:end] {
		marker.Absorbed = append(marker.Absorbed, m.GetUid())
	}
	result := append(append(append([]*sessionsv1.Message{}, messages[:start]...), marker), messages[end:]...)
	if !supersede {
		return result
	}
	// A summary of the batch kind goes only when the rolling summary was read back from it alone, as one holds more history otherwise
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

// Messages of the user left side by side merged into one. The merged message records the uids of the messages folded into it, counts the
// stored messages it joins while it stands for stored messages alone, and takes over the stored messages each one stood for
func mergeUsers(messages []*sessionsv1.Message) []*sessionsv1.Message {
	plain := func(m *sessionsv1.Message) bool {
		return m != nil && isUser(m) && !m.GetSummary() && len(m.GetMedia()) == 0
	}
	var out []*sessionsv1.Message
	// Whether each message of out gives the model its stored message as it was read, which a merge that changes its text ends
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
		// A message that was never stored folded in ends the count: the merged message no longer stands for stored messages alone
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

// Logs one content free line of a micro compaction pass, the size of its exchange below zero when it names none, with the summarising model
// of the pass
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
