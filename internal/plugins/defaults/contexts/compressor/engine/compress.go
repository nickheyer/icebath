package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// begin resets per-attempt fields and initializes a new telemetry record.
func (c *compressor) begin(request *contexts.Request) {
	c.dropped, c.fallbackUsed, c.feasibilitySkip = 0, false, false
	c.lastError, c.auxFailedModel, c.auxFailure = "", "", ""
	c.aborted, c.overloadDegraded, c.madeProgress = false, false, false
	c.terminal = nil
	c.rearmBefore = c.pruneRearm
	c.record = contexts.Record{Attempt: strings.ReplaceAll(uuid.NewString(), "-", ""), Window: c.window, Threshold: c.threshold, Method: "none",
		Focus: request.Focus != ""}
	if request.Force {
		c.liftCooldown()
		c.backoffUntil = time.Time{}
	}
}

// Compress summarizes the compressible middle of request.Messages, releasing the mutex across model, store, and window checks.
// Returns an error if ctx ends or a newer attempt supersedes this generation.
func (c *compressor) Compress(ctx context.Context, env *contexts.Env, request *contexts.Request) (*contexts.Result, error) {
	c.mu.Lock()
	// Ignore already-cancelled attempts so they do not supersede active attempts.
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	c.attempt++
	gen := c.attempt
	c.begin(request)
	c.mu.Unlock()
	// Flush queued store mutations after releasing the lock.
	defer c.flush(ctx)
	// Deterministic fallback skips auxiliary model checks.
	if !request.Deterministic {
		if err := c.feasibility(ctx, env); err != nil {
			return nil, err
		}
	}
	// The exact originals of the tool results this compaction shortens are archived where read_file reaches them; the files of an
	// attempt that hands back no compaction are removed once the lock is released, and those of one that is not committed when it
	// settles (archives.go).
	var written []string
	handed := false
	defer func() {
		if !handed {
			tools.DiscardArchives(written)
		}
	}()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.owns(ctx, gen) {
		return nil, lost(ctx)
	}
	messages := request.Messages
	unchanged := func(class string) (*contexts.Result, error) {
		c.record.Failure = class
		return c.result(messages), nil
	}
	// Apply aggressive tail sizing only for this attempt.
	c.aggressive = request.Aggressive
	n := len(messages)
	least := c.headSize(messages) + 3 + 1
	if c.aggressive {
		least = c.headSize(messages) + 1
	}
	if n <= least {
		c.aggressive = false
		c.structuralNoOp(fmt.Sprintf("only %s (need > %d)", strs.Count(n, "message"), least), n)
		return unchanged("insufficient_messages")
	}
	shown := request.Tokens
	if shown <= 0 {
		// Fall back to last provider prompt count if available (negative means invalidated by prior compaction).
		shown = max(c.lastPrompt, 0)
	}
	if shown == 0 {
		shown = c.messageTokens(messages)
	}
	c.record.MainProvider, c.record.MainModel, c.record.Estimated = env.Route.Provider, env.Route.Model, shown
	sparedStart, sparedEnd := c.sparedRound(messages)
	canonical := dropBlankEchoes(messages)
	working, pruned := c.pruneResults(messages, c.s.protectLast, c.tailBudget, pruneMinChars)
	working, owned := c.archiveUnlocked(ctx, gen, env, messages, working, &written)
	if !owned {
		return nil, lost(ctx)
	}
	if pruned > 0 {
		log.Info().Msg("Pre-compression: pruned " + strs.Count(pruned, "old tool result"))
	}
	working = dropBlankEchoes(working)
	start, end := c.middle(working)
	c.aggressive = false
	c.record.Messages = len(working)
	if start >= end {
		c.regions(working, start, end, nil)
		c.structuralNoOp(fmt.Sprintf("compress_start (%d) >= compress_end (%d) - transcript fits within tail budget", start, end), len(working))
		return unchanged("no_compressible_window")
	}
	fresh := request.Force || request.Focus != "" || request.Bypass
	// takePrepared releases the lock while awaiting an in-flight background summary.
	prepared := c.takePrepared(ctx, env, working, start, fresh, strings.TrimSpace(request.Memory) != "")
	if !c.owns(ctx, gen) {
		return nil, lost(ctx)
	}
	if prepared != nil {
		end = prepared.end
	}
	turns := slices.Clone(working[start:end])
	if c.s.tailMode == contextsconfig.TailLean {
		demoted, _ := demoteStaleTail(working, end, c.session)
		if working, owned = c.archiveUnlocked(ctx, gen, env, working, demoted, &written); !owned {
			return nil, lost(ctx)
		}
	}
	scan := c.scanHandoffs(working, start, end, turns)
	turns = scan.turns
	c.regions(working, start, end, turns)
	if len(turns) == 0 {
		c.structuralNoOp(fmt.Sprintf("window %d-%d contains only prior handoff summaries", start, end), len(working))
		return unchanged("empty_post_handoff_window")
	}
	log.Info().Msgf("Context compression triggered (%d tokens >= %d threshold)", shown, c.threshold)
	log.Info().Msgf("Model context limit: %d tokens (%.0f%% = %d)", c.window, c.percent*100, c.threshold)
	log.Info().Msgf("Summarizing turns %d-%d (%d turns), protecting %d head + %d tail messages",
		start+1, end, len(turns), start, len(working)-scan.tailStart)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	skips := c.prellmSkips
	skip := !(request.Force || prepared != nil) && (c.benched() || c.tooSmall(c.messageTokens(turns), start, end))
	if c.prellmSkips != skips {
		c.record.Skips = c.prellmSkips
	}
	summary := ""
	switch {
	case prepared != nil:
		c.adopt(prepared)
		summary = prepared.summary
	case request.Deterministic:
		c.lastError = "Summary model stalled on all providers."
		c.record.Failure = "stall_deterministic_fallback"
	case !skip:
		focus := request.Focus
		if focus == "" {
			focus = deriveFocus(profileOf(env), working)
		}
		pin := pinned{}
		if request.Entry {
			if pin.entry = entryOf(env); pin.entry == "" {
				log.Info().Msg("Skipping compression stall fallback: compression task is missing a fallback_chain entry")
				c.record.Failure = "no_fallback_entry"
				c.previous, c.hasUser = scan.previous, scan.hasUser
				return c.result(messages), nil
			}
		}
		got, err := c.summarize(ctx, env, gen, turns, focus, request.Memory, request.Bypass, pin, request.Aggressive)
		if err != nil {
			return nil, err
		}
		summary = got
		if summary == "" && c.abort(end-start, scan) {
			return c.result(messages), nil
		}
	}
	if summary == "" {
		summary = c.fallback(profileOf(env), turns, end-start, skip)
	}
	// The summary lists the archives the rows it replaces pointed at, including those of the prior summaries it folds in.
	folded := slices.Clone(turns)
	for i := range scan.summaries {
		if i < len(working) {
			folded = append(folded, working[i])
		}
	}
	summary = archiveListed(env, summary, folded, append(head(working, start), tail(working, end, scan.tailStart, scan.summaries)...))
	compressed := c.assemble(working, start, end, scan, summary)
	handed, c.archives = true, append(c.archives, written...)
	result := c.result(c.finish(compressed, canonical, len(working), sparedEnd > sparedStart))
	result.Pruned = pruned
	return result, nil
}

// entryOf returns the first non-empty entry in the compression task's fallback chain.
func entryOf(env *contexts.Env) string {
	if env.Aux == nil {
		return ""
	}
	for _, entry := range env.Aux.Chain(Task) {
		if entry = strings.TrimSpace(entry); entry != "" {
			return entry
		}
	}
	return ""
}

// regions records rough token estimates for head, middle, and tail segments using the learned image token cost.
func (c *compressor) regions(messages []*sessionsv1.Message, start, end int, middle []*sessionsv1.Message) {
	image := c.imageTokens()
	c.record.Head = contexts.Estimate(span(messages, 0, start), image, nil)
	c.record.Middle = contexts.Estimate(middle, image, nil)
	c.record.Tail = contexts.Estimate(span(messages, end, len(messages)), image, nil)
}

// result builds the Result and populates its telemetry Method from the attempt outcome.
func (c *compressor) result(messages []*sessionsv1.Message) *contexts.Result {
	result := &contexts.Result{Messages: messages, Aborted: c.aborted, Fallback: c.fallbackUsed, Dropped: c.dropped, Skipped: c.feasibilitySkip,
		Failure: c.lastError, AuxModel: c.auxFailedModel, AuxFailure: c.auxFailure, Record: c.record}
	if left := time.Until(c.cooldownUntil); left > 0 {
		result.Cooldown = left.Seconds()
	}
	result.Record.Method, result.Record.Dropped = "llm_summary", c.dropped
	switch {
	case !c.madeProgress:
		result.Record.Method = "none"
	case c.fallbackUsed:
		result.Record.Method = "deterministic_fallback"
	case c.auxFailure != "":
		result.Record.Method = "aux_fallback_main"
	}
	return result
}

// abort checks whether a summary failure is terminal or configured to abort compression, preserving messages unchanged.
func (c *compressor) abort(skipped int, scan handoffScan) bool {
	terminal := c.terminalFailure()
	if terminal == nil && !c.s.abortOnFailure {
		return false
	}
	c.dropped, c.fallbackUsed, c.aborted = 0, false, true
	class, message := "summary_generation_aborted", "Summary generation failed; aborting compression (compression.abort_on_summary_failure=true). %s "+
		"preserved unchanged. The session is frozen until the next /compress or /new."
	if terminal != nil {
		class, message = terminal.class, terminal.message
	}
	c.record.Failure = class
	c.previous = scan.previous
	log.Warn().Msgf(message, strs.Count(skipped, "message"))
	return true
}

// fallback builds a redacted deterministic summary when LLM summarization is skipped or fails.
func (c *compressor) fallback(profile string, turns []*sessionsv1.Message, dropped int, skipped bool) string {
	if skipped {
		log.Info().Msg("Pre-LLM summary skip: inserting deterministic fallback context summary")
	} else {
		log.Warn().Msg("Summary generation failed: inserting deterministic fallback context summary")
	}
	c.dropped, c.fallbackUsed = dropped, true
	switch {
	case c.overloadDegraded:
		c.record.Failure = "summary_overload_degraded"
	case c.record.Failure != "":
	case skipped:
		c.record.Failure = "feasibility_skip"
	default:
		c.record.Failure = "summary_generation_failed"
	}
	reason := ""
	if !skipped {
		reason = c.lastError
	}
	summary := c.staticSummary(profile, turns, reason)
	c.previous = stripPrefix(summary)
	return summary
}

// handoffScan stores unwrapped turns from prior summaries, summary indices, tail start index, and rollback state.
type handoffScan struct {
	turns     []*sessionsv1.Message
	summaries map[int]bool
	tailStart int
	previous  string
	hasUser   *bool
}

// scanHandoffs extracts prior summary context and unwraps any summaries inside the compression window.
func (c *compressor) scanHandoffs(messages []*sessionsv1.Message, start, end int, turns []*sessionsv1.Message) handoffScan {
	scan := handoffScan{turns: turns, summaries: map[int]bool{}, tailStart: end, previous: c.previous, hasUser: c.hasUser}
	var hits []int
	var bodies []string
	for i, m := range messages {
		if contexts.IsSummary(m) {
			hits = append(hits, i)
			if body := stripPrefix(contexts.Text(m)); body != "" {
				bodies = append(bodies, body)
			}
		}
	}
	realUser := hasRealUser(messages)
	if len(hits) == 0 {
		c.previous = ""
		c.hasUser = &realUser
		return scan
	}
	last := hits[len(hits)-1]
	if c.previous == "" {
		c.previous = strings.Join(bodies, "\n\n")
	}
	switch {
	case realUser:
		c.hasUser = &realUser
	case c.hasUser == nil:
		said := !strings.Contains(stripPrefix(contexts.Text(messages[last])), noUserTask)
		c.hasUser = &said
	}
	for _, i := range hits {
		scan.summaries[i] = true
	}
	var window []*sessionsv1.Message
	for i := start; i <= last && i < len(messages); i++ {
		m := messages[i]
		if scan.summaries[i] {
			if unwrapped := contexts.Unwrap(m); unwrapped != nil {
				window = append(window, unwrapped)
			}
			continue
		}
		if i < last {
			window = append(window, m)
		}
	}
	scan.turns = append(window, span(messages, last+1, end)...)
	if last >= end {
		scan.tailStart = last + 1
	}
	return scan
}

// head returns the preserved prefix messages with any summary markers unwrapped.
func head(messages []*sessionsv1.Message, start int) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range messages[:start] {
		if unwrapped := contexts.Unwrap(m); unwrapped != nil {
			out = append(out, unwrapped)
		}
	}
	return out
}

// tail returns the preserved suffix messages, omitting summaries already folded into the new compaction.
func tail(messages []*sessionsv1.Message, end, tailStart int, summaries map[int]bool) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for i := max(end, tailStart); i < len(messages); i++ {
		if summaries[i] && i >= tailStart {
			continue
		}
		if unwrapped := contexts.Unwrap(messages[i]); unwrapped != nil {
			out = append(out, unwrapped)
		}
	}
	return out
}

// visibleRole returns a message's chat role, or false for tool results and tool-calling assistant turns.
func visibleRole(m *sessionsv1.Message) (sessionsv1.Role, bool) {
	if isTool(m) || calls(m) {
		return 0, false
	}
	return m.GetRole(), true
}

func lastVisible(messages []*sessionsv1.Message) (sessionsv1.Role, bool) {
	for i := len(messages) - 1; i >= 0; i-- {
		if role, ok := visibleRole(messages[i]); ok {
			return role, true
		}
	}
	return 0, false
}

// placement computes the summary role, whether it must merge into the first tail message, whether user role is forced, and the first visible tail index.
func placement(compressed, tailRows []*sessionsv1.Message, start int) (sessionsv1.Role, bool, bool, int) {
	lastHead, known := sessionsv1.Role_ROLE_USER, true
	if len(compressed) > 0 {
		lastHead, known = lastVisible(compressed)
	}
	first, firstRole := -1, sessionsv1.Role(0)
	for i, m := range tailRows {
		if role, ok := visibleRole(m); ok {
			first, firstRole = i, role
			break
		}
	}
	said := slices.ContainsFunc(append(slices.Clone(compressed), tailRows...), func(m *sessionsv1.Message) bool {
		return isUser(m) && strings.TrimSpace(contexts.Text(m)) != ""
	})
	forceUser := start == 0 || known && lastHead == sessionsv1.Role_ROLE_SYSTEM || !said
	role := sessionsv1.Role_ROLE_ASSISTANT
	if !known || lastHead == sessionsv1.Role_ROLE_ASSISTANT || lastHead == sessionsv1.Role_ROLE_TOOL || forceUser {
		role = sessionsv1.Role_ROLE_USER
	}
	merge := false
	if first >= 0 && role == firstRole {
		flipped := sessionsv1.Role_ROLE_USER
		if role == sessionsv1.Role_ROLE_USER {
			flipped = sessionsv1.Role_ROLE_ASSISTANT
		}
		if known && flipped != lastHead && !forceUser {
			role = flipped
		} else {
			merge = len(tailRows) > 0
		}
	}
	return role, merge, forceUser, first
}

// mergeInto embeds summary into a tail message while preserving role alternation.
func (c *compressor) mergeInto(m *sessionsv1.Message, summary string, role sessionsv1.Role, forceUser bool) *sessionsv1.Message {
	old := contexts.Text(m)
	var text string
	if forceUser && role == sessionsv1.Role_ROLE_USER {
		text = summary + "\n\n" + contexts.EndMarker + "\n\n" + old
	} else {
		text = contexts.PriorHeader + "\n" + old + "\n\n" + contexts.Delimiter + "\n\n" + summary + "\n\n" + contexts.EndMarker
	}
	out := contexts.Rewritten(m, text)
	out.Summary = true
	return out
}

// assemble joins head, summary, and tail, inserting the summary as a standalone message or merging it into the first tail message to keep role alternation valid.
func (c *compressor) assemble(messages []*sessionsv1.Message, start, end int, scan handoffScan, summary string) []*sessionsv1.Message {
	compressed := head(messages, start)
	tailRows := tail(messages, end, scan.tailStart, scan.summaries)
	summary, compressed, tailRows = withSkillSafety(summary, compressed, tailRows)
	role, merge, forceUser, first := placement(compressed, tailRows, start)
	// Propagate data-use labels from all compacted messages and incorporated prior summaries.
	summed := slices.Clone(span(messages, start, max(end, scan.tailStart)))
	for i := range scan.summaries {
		if i < len(messages) {
			summed = append(summed, messages[i])
		}
	}
	if !merge {
		compressed = append(compressed, &sessionsv1.Message{Role: role, Text: summary + "\n\n" + contexts.EndMarker, Summary: true, ModelOnly: true,
			DataUse: contexts.DataUse(summed)})
	}
	target := 0
	if forceUser && first >= 0 {
		target = first
	}
	for i, m := range tailRows {
		if merge && i == target {
			m = c.mergeInto(m, summary, role, forceUser)
			m.DataUse = contexts.DataUse(append([]*sessionsv1.Message{m}, summed...))
		}
		compressed = append(compressed, m)
	}
	return compressed
}

// sanitizePairs removes orphaned tool results and strips unanswered tool calls (except on the trailing assistant message),
// recording dropped row provenance on adjacent surviving messages.
func sanitizePairs(messages []*sessionsv1.Message) []*sessionsv1.Message {
	calledIDs, answeredIDs := map[string]bool{}, map[string]bool{}
	for _, m := range messages {
		for _, call := range m.GetToolCalls() {
			calledIDs[call.GetId()] = true
		}
		if isTool(m) {
			answeredIDs[m.GetToolCallId()] = true
		}
	}
	var kept, leading []*sessionsv1.Message
	orphans := 0
	for _, m := range messages {
		if isTool(m) && !calledIDs[m.GetToolCallId()] {
			orphans++
			if len(kept) == 0 {
				leading = append(leading, m)
				continue
			}
			survivor := contexts.Copy(kept[len(kept)-1])
			countUnnamed(survivor, m)
			absorb(survivor, m)
			kept[len(kept)-1] = survivor
			continue
		}
		kept = append(kept, m)
	}
	if len(kept) > 0 && len(leading) > 0 {
		first := contexts.Copy(kept[0])
		for _, m := range leading {
			countUnnamed(first, m)
			absorb(first, m)
		}
		kept[0] = first
	}
	if orphans > 0 {
		log.Info().Msg("Compression sanitizer: removed " + strs.Count(orphans, "orphaned tool result"))
	}
	trailing := -1
	for i := len(kept) - 1; i >= 0; i-- {
		if !isTool(kept[i]) {
			if isAssistant(kept[i]) {
				trailing = i
			}
			break
		}
	}
	stripped := 0
	for i, m := range kept {
		if !calls(m) || i == trailing {
			continue
		}
		var answered []*sessionsv1.ToolCall
		for _, call := range m.GetToolCalls() {
			if answeredIDs[call.GetId()] {
				answered = append(answered, call)
			}
		}
		if len(answered) == len(m.GetToolCalls()) {
			continue
		}
		stripped += len(m.GetToolCalls()) - len(answered)
		out := contexts.Rewritten(m, contexts.Text(m))
		out.ToolCalls = answered
		if len(answered) == 0 && strings.TrimSpace(contexts.Text(out)) == "" {
			out = contexts.Rewritten(out, "(tool call removed)")
			out.ToolCalls = nil
		}
		kept[i] = out
	}
	if stripped > 0 {
		log.Info().Msg("Compression sanitizer: stripped " + strs.Count(stripped, "orphaned tool call") + " from assistant messages")
	}
	return kept
}

// absorb transfers stored row IDs, unnamed counts, and retired metadata from dropped onto survivor.
func absorb(survivor, dropped *sessionsv1.Message) {
	for _, id := range append([]int64{dropped.GetId()}, dropped.GetAbsorbedIds()...) {
		if id > 0 && id != survivor.GetId() && !slices.Contains(survivor.AbsorbedIds, id) {
			survivor.AbsorbedIds = append(survivor.AbsorbedIds, id)
		}
	}
	survivor.Unnamed += dropped.GetUnnamed()
	for _, r := range dropped.GetRetired() {
		survivor.Retired = append(survivor.Retired, &sessionsv1.Retired{Role: r.GetRole(), Text: r.GetText(), CallId: r.GetCallId(),
			CallIds: slices.Clone(r.GetCallIds())})
	}
}

// countUnnamed increments survivor.Unnamed and records matching metadata when dropped is missing a stored row ID.
func countUnnamed(survivor, dropped *sessionsv1.Message) {
	loaded := func(m *sessionsv1.Message) bool { return m.GetId() > 0 || m.GetUnnamed() > 0 }
	if !loaded(survivor) || !loaded(dropped) || dropped.GetId() > 0 {
		return
	}
	survivor.Unnamed++
	if !slices.ContainsFunc(dropped.GetRetired(), (*sessionsv1.Retired).GetOwn) {
		var ids []string
		for _, call := range dropped.GetToolCalls() {
			ids = append(ids, call.GetId())
		}
		survivor.Retired = append(survivor.Retired, &sessionsv1.Retired{Role: dropped.GetRole(), Text: contexts.Text(dropped),
			CallId: dropped.GetToolCallId(), CallIds: ids})
	}
}

// mergedReplay reports whether a summary message includes an in-flight user task restatement after its end marker.
func mergedReplay(m *sessionsv1.Message) bool {
	if !contexts.IsSummary(m) {
		return false
	}
	text := contexts.Text(m)
	i := strings.LastIndex(text, contexts.EndMarker)
	if i < 0 {
		return false
	}
	rest := strings.TrimLeftFunc(text[i+len(contexts.EndMarker):], unicode.IsSpace)
	return strings.HasPrefix(rest, inflightHeader) && strings.TrimSpace(strings.TrimPrefix(rest, inflightHeader)) != ""
}

// inflight returns the latest user message if no non-empty assistant text response has answered it yet.
func inflight(messages []*sessionsv1.Message) *sessionsv1.Message {
	last := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if contexts.RealUser(messages[i]) || mergedReplay(messages[i]) {
			last = i
			break
		}
	}
	if last < 0 {
		return nil
	}
	for i := len(messages) - 1; i > last; i-- {
		m := messages[i]
		if !isAssistant(m) || len(m.GetToolCalls()) > 0 {
			break
		}
		if strings.TrimSpace(contexts.Text(m)) != "" {
			return nil
		}
	}
	return messages[last]
}

// restate re-appends an unfinished user request after the summary handoff so the model continues the task.
func restate(compressed []*sessionsv1.Message, pending *sessionsv1.Message) []*sessionsv1.Message {
	if pending == nil || len(compressed) == 0 {
		return compressed
	}
	carrier := -1
	for i := len(compressed) - 1; i >= 0; i-- {
		if contexts.IsSummary(compressed[i]) {
			carrier = i
			break
		}
	}
	if carrier < 0 {
		return compressed
	}
	for _, m := range compressed[carrier+1:] {
		if contexts.RealUser(m) {
			return compressed
		}
	}
	_, after, found := strings.Cut(contexts.Text(compressed[carrier]), contexts.EndMarker)
	if !found || strings.TrimSpace(after) != "" {
		return compressed
	}
	task := restated(spoken(pending))
	if task == "" {
		return compressed
	}
	log.Info().Msg("Re-appending in-flight user task after compaction handoff (#100818)")
	compressed = slices.Clone(compressed)
	lastRole, _ := lastVisible(compressed)
	var replay *sessionsv1.Message
	if mergedReplay(pending) {
		replay = &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: inflightHeader + "\n" + task}
	} else {
		replay = contexts.Copy(pending)
		replay.Text, replay.Sent, replay.Carriers, replay.Id, replay.Time = inflightHeader+"\n"+task, "", nil, 0, nil
	}
	// Mark ModelOnly so the transcript shows the original user message once.
	replay.ModelOnly, replay.Display = true, contexts.Restatement
	if uid := replay.GetUid(); uid != "" {
		// Remove earlier copies of this user message so the model sees it only after the handoff.
		summary := compressed[carrier]
		kept := slices.DeleteFunc(slices.Clone(compressed), func(m *sessionsv1.Message) bool {
			return m != summary && isUser(m) && m.GetUid() == uid
		})
		if len(kept) != len(compressed) {
			if !isUser(kept[0]) {
				if _, visible := visibleRole(summary); visible {
					kept = slices.DeleteFunc(kept, func(m *sessionsv1.Message) bool { return m == summary })
					kept = slices.Insert(kept, 0, summary)
				} else {
					kept = compressed
				}
			}
			if len(kept) != len(compressed) {
				at := slices.Index(kept, summary)
				prior, _ := lastVisible(kept[:at])
				if role, visible := visibleRole(summary); visible && role == sessionsv1.Role_ROLE_ASSISTANT && prior != sessionsv1.Role_ROLE_USER {
					flipped := contexts.Copy(summary)
					flipped.Role = sessionsv1.Role_ROLE_USER
					kept[at] = flipped
				}
				lastRole, _ = lastVisible(kept)
				compressed = kept
				carrier = slices.IndexFunc(compressed, contexts.IsSummary)
				for i := len(compressed) - 1; i >= 0; i-- {
					if contexts.IsSummary(compressed[i]) {
						carrier = i
						break
					}
				}
			}
		}
		replay.Uid = ""
	}
	if lastRole == sessionsv1.Role_ROLE_USER {
		merged := contexts.Rewritten(compressed[carrier], contexts.Text(compressed[carrier])+"\n\n"+inflightHeader+"\n"+task)
		merged.Absorbed = append(merged.Absorbed, pending.GetUid())
		merged.DataUse = contexts.DataUse([]*sessionsv1.Message{merged, pending})
		compressed[carrier] = merged
		return compressed
	}
	return append(compressed, replay)
}

// stripHistoricalMedia removes media attachments from older messages while keeping the latest user/tool media and any spared round.
func stripHistoricalMedia(messages []*sessionsv1.Message, sparedStart, sparedEnd int) []*sessionsv1.Message {
	newest := func(role sessionsv1.Role) int {
		for i := len(messages) - 1; i >= 0; i-- {
			if messages[i].GetRole() == role && len(messages[i].GetMedia()) > 0 {
				return i
			}
		}
		return -1
	}
	anchor, toolAnchor := newest(sessionsv1.Role_ROLE_USER), newest(sessionsv1.Role_ROLE_TOOL)
	if anchor <= 0 && toolAnchor < 0 {
		return messages
	}
	stale := func(i int, m *sessionsv1.Message) bool {
		if i >= sparedStart && i < sparedEnd {
			return false
		}
		return 0 < anchor && i < anchor || anchor == 0 && i == 0 && toolAnchor > 0 || isTool(m) && i != toolAnchor
	}
	out := slices.Clone(messages)
	for i, m := range messages {
		if len(m.GetMedia()) == 0 || !stale(i, m) {
			continue
		}
		if isTool(m) {
			out[i] = stripToolImages(m)
			continue
		}
		fresh := contexts.Rewritten(m, strings.TrimSpace(contexts.Text(m)+"\n"+attachedPlaceholder))
		fresh.Media = nil
		out[i] = fresh
	}
	return out
}

// finish repairs tool call/result pairs, restates any in-flight user task, strips old media, and updates compression stats.
func (c *compressor) finish(compressed, original []*sessionsv1.Message, n int, spareImages bool) []*sessionsv1.Message {
	compressed = sanitizePairs(compressed)
	sparedStart, sparedEnd := 0, 0
	if spareImages {
		sparedStart, sparedEnd = pendingRound(compressed)
	}
	compressed = restate(compressed, inflight(original))
	c.compressions++
	compressed = stripHistoricalMedia(compressed, sparedStart, sparedEnd)
	image := c.imageTokens()
	before, after := contexts.Estimate(original, image, nil), contexts.Estimate(compressed, image, nil)
	c.savings = 0
	if before > 0 {
		c.savings = float64(before-after) / float64(before) * 100
	}
	log.Info().Msgf("Compressed: %d -> %d messages (~%d tokens saved, %.0f%%)", n, len(compressed), before-after, c.savings)
	log.Info().Msgf("Compression #%d complete", c.compressions)
	c.record.Before, c.record.After, c.record.Left = before, after, len(compressed)
	c.madeProgress = true
	c.micro.resetCursor()
	c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
	return compressed
}
