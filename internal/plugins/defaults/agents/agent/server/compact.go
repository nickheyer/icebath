package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// manualMinimum is the minimum number of messages required for manual compaction.
const manualMinimum = 4

// compactJob describes a user-requested compaction task queued on the session.
type compactJob struct {
	focus      string
	aggressive bool
	// Trailing exchanges to preserve verbatim, or 0 to compact the entire session.
	keep int
	// True for the background summary of a session left idle, which runs only when the idle gates admit it (idle.go).
	idle bool
}

// compressArgs parses /compress flags (--preview, --aggressive, --keep/-k, "up to here") and focus text.
func compressArgs(argument string) (preview, aggressive bool, keep int, focus string) {
	var rest []string
	for _, word := range strings.Fields(argument) {
		switch strings.ToLower(word) {
		case "--preview", "--dry-run", "--dryrun":
			preview = true
		case "--aggressive":
			aggressive = true
		default:
			rest = append(rest, word)
		}
	}
	text := strings.Join(rest, " ")
	lower := strings.ToLower(text)
	if strings.HasPrefix(lower, "up to here") {
		lower, text = lower[len("up to "):], text[len("up to "):]
	}
	words := strings.Fields(lower)
	switch {
	case len(words) == 0:
		return preview, aggressive, 0, ""
	case words[0] == "here":
		keep = keepLast
		if len(words) >= 2 {
			keep = keepCount(words[1])
		}
		return preview, aggressive, keep, ""
	case (words[0] == "--keep" || words[0] == "-k") && len(words) >= 2:
		return preview, aggressive, keepCount(words[1]), ""
	case strings.HasPrefix(words[0], "--keep="):
		return preview, aggressive, keepCount(strings.TrimPrefix(words[0], "--keep=")), ""
	}
	return preview, aggressive, 0, text
}

// keepCount parses a positive keep count (supporting Unicode digits), clamped to maxKeepLast or defaulting to keepLast.
func keepCount(value string) int {
	digits := strings.Map(func(r rune) rune {
		if r > unicode.MaxASCII && unicode.IsDigit(r) {
			for _, table := range unicode.Nd.R16 {
				if lo, hi := rune(table.Lo), rune(table.Hi); r >= lo && r <= hi {
					return '0' + (r-lo)/rune(table.Stride)%10
				}
			}
			for _, table := range unicode.Nd.R32 {
				if lo, hi := rune(table.Lo), rune(table.Hi); r >= lo && r <= hi {
					return '0' + (r-lo)/rune(table.Stride)%10
				}
			}
		}
		return r
	}, value)
	n, err := strconv.ParseInt(digits, 10, 64)
	if err != nil && !errors.Is(err, strconv.ErrRange) {
		return keepLast
	}
	if errors.Is(err, strconv.ErrRange) && strings.HasPrefix(digits, "-") || n < 1 {
		return 1
	}
	return int(min(n, maxKeepLast))
}

// Compact queues or runs manual compaction for /compress, or returns a dry-run preview.
func (a *Agent) Compact(ctx context.Context, id, argument string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	preview, aggressive, keep, focus := compressArgs(argument)
	if preview {
		return a.preview(ctx, r, keep, focus)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cx.running {
		return "Older messages are already being summarized. Wait for that to finish.", nil
	}
	// Place user-requested compaction ahead of queued messages.
	r.release()
	r.push(queued{compact: &compactJob{focus: focus, aggressive: aggressive, keep: keep}})
	if r.busy {
		return "Summarizing is queued. It runs when the current reply finishes.", nil
	}
	return "", a.kick(r)
}

// preview calculates and formats a dry-run summary of what /compress would compact.
func (a *Agent) preview(ctx context.Context, r *run, keep int, focus string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return "", err
	}
	// Estimate token cost using the full message history, active prompt, and tools.
	_, route, _ := a.currentBy(r, a.viewing(r))
	weigh := a.weigher(ctx, r, store, a.settings(r), route)
	head, tail := history, []*sessionsv1.Message(nil)
	if keep > 0 {
		head, tail = splitKeep(history, keep)
	}
	lines := []string{"This is a preview, and nothing was changed.", fmt.Sprintf("It would summarize %s out of %s (the request currently uses about %s tokens).",
		strs.Number(float64(len(head))), strs.Count(len(history), "message"), strs.Thousands(weigh(history)))}
	switch {
	case keep > 0 && len(tail) > 0:
		lines = append(lines, fmt.Sprintf("Your last %s and their replies will be preserved verbatim (%s total).", strs.Count(keep, "message"),
			strs.Count(len(tail), "message")))
	case keep > 0:
		lines = append(lines, "Keeping that many would retain every message, so the entire session would be summarized.")
	}
	if focus != "" {
		lines = append(lines, "The summary would focus on “"+focus+"”.")
	}
	lines = append(lines, "Run the command again without --preview to summarize.")
	return strings.Join(lines, "\n"), nil
}

// uncheckpointed rejects hosted providers (such as Codex app server) when Require a checkpoint is enabled because they compact without checkpointing.
func (a *Agent) uncheckpointed(settings *config.Config, route provider.Route) error {
	if !settings.GetBool(contextsconfig.CheckpointRequired) || !a.transports.Holds(route) {
		return nil
	}
	return fmt.Errorf("%s manages session messages itself and summarizes without a checkpoint, so it cannot run while Require a "+
		"checkpoint is enabled. Disable Require a checkpoint in /settings, or switch models with /model.", route.Provider)
}

// compactNow executes a manual compaction under the session turn and reports the result.
func (a *Agent) compactNow(ctx context.Context, r *run, job *compactJob) error {
	if job.idle {
		return a.compactIdle(ctx, r)
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	a.restore(ctx, r)
	settings := a.settings(r)
	instance, route, err := a.current(r)
	if err != nil {
		return err
	}
	began := time.Now()
	if err := a.uncheckpointed(settings, route); err != nil {
		a.logHeld(ctx, r, settings, route, began, attemptEnd{status: "aborted", failure: raisedClass(ctx, err)})
		return err
	}
	// Delegate compaction to providers that manage session history directly.
	if done, held, err := a.transports.Compact(ctx, settings, route, r.sessionID()); held {
		a.logHeld(ctx, r, settings, route, began, heldEnd(ctx, done, err))
		if err != nil {
			return err
		}
		a.tell(r, done.Said)
		return nil
	}
	aux := a.helpers(r, settings, route)
	env := a.contextEnv(ctx, r, settings, instance, route, aux)
	engine := a.engine(r, env)
	if engine == nil {
		return errors.New("Cannot summarize this session because no compaction method is configured. Check Method in /settings long sessions.")
	}
	history, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil {
		return err
	}
	if len(history) < manualMinimum {
		a.tell(r, fmt.Sprintf("Too few messages to summarize yet (requires at least %d messages).", manualMinimum))
		return nil
	}
	if !engine.Compressible(history) && job.keep == 0 && !job.aggressive {
		a.tell(r, "Nothing to summarize yet because all messages are within the protected range configured by First messages kept and Last "+
			"messages kept in /settings messages kept.")
		return nil
	}
	// Use consistent prompt, tools, and pricing before and after to compare token counts.
	weigh := a.weigher(ctx, r, store, settings, route)
	before := weigh(history)
	a.tell(r, fmt.Sprintf("Summarizing %s, about %s tokens.", strs.Count(len(history), "message"), strs.Thousands(before)))
	done, err := a.compress(ctx, r, settings, env, engine, compressing{trigger: "manual", tokens: before, focus: job.focus, force: true, bypass: true,
		aggressive: job.aggressive, keep: job.keep})
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		return errors.New("The summary failed, so nothing changed. " + strs.Full(maskedFailure(settings.Profile(), err.Error())))
	}
	switch done.reason {
	case "lock":
		a.tell(r, lockNotice(r.lockHolder()))
		return nil
	case "stale":
		a.tell(r, "Skipped summary because session messages changed concurrently. Try again.")
		return nil
	case "saturated":
		a.tell(r, "Skipped summary because too many summaries are currently running. Try again shortly.")
		return nil
	case "timeout":
		return nil
	}
	switch {
	// If a concurrent compaction rotated the session, reload current messages as the post-compaction state.
	case done.reason == "rotated" && done.stored:
		now, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return err
		}
		done.before, done.after = history, now
	// Treat aborted pre-read attempts as unchanged.
	case done.before == nil:
		done.before, done.after = history, history
	}
	after := weigh(done.after)
	a.settle(r, settings)
	a.tell(r, a.feedback(settings.Profile(), done, before, after, job.focus))
	return nil
}

// weigher returns a token estimator matching manual compaction sizing (upstream estimate_request_tokens) using the active prompt, tools, and run pricing.
func (a *Agent) weigher(ctx context.Context, r *run, store sessions.Store, settings *config.Config, route provider.Route) func(
	[]*sessionsv1.Message) int {
	p := r.pricing()
	r.mu.Lock()
	built, last := r.system, r.sent
	r.mu.Unlock()
	var head system
	if built != nil {
		head = *built
	} else {
		head.text, head.spans = heldPrompt(ctx, store, r.sessionID())
		head.prefill, _ = a.examples.of(r.sessionID(), r.bareSettings(), settings, r.shell())
		head.overlay = agentprompt.Overlay(settings, r.shell())
		if c := r.subagent(); c != nil {
			head.overlay = c.prompt
		}
	}
	start := head.messages(settings, route, route)
	var definitions []map[string]any
	if last != nil && last.request != nil {
		definitions = last.request.Tools
	}
	return func(messages []*sessionsv1.Message) int {
		if len(messages) == 0 {
			return 0
		}
		return requestTokens(p, noted(settings, route, start, messages), sent(messages), definitions)
	}
}

// unreadHolder is the placeholder when a locking holder name cannot be read.
const unreadHolder = "another compression for this session"

// lockHolder extracts the name of the process holding the summary lock, or "" if unknown.
func (r *run) lockHolder() string {
	r.mu.Lock()
	deferred := r.cx.deferred
	r.mu.Unlock()
	holder, held := strings.CutPrefix(deferred, "lock:")
	if !held || holder == unreadHolder {
		return ""
	}
	return strings.TrimSpace(holder)
}

// lockNotice formats a user-facing message explaining why a summary lock blocked compaction.
func lockNotice(holder string) string {
	if holder != "" {
		return "Another summary of this session is already running (" + holder + "). Wait for it to finish."
	}
	return "Could not summarize because the session summary lock could not be acquired. Another summary may be running or the " +
		"lock check failed. Try again shortly."
}

// dataUseNote explains why compaction was skipped for sessions containing connected-app data.
const dataUseNote = "The summary model may train on your data and this session contains data from a connected app, so summarizing was " +
	"skipped. Choose a non-training summary model in /settings summaries, or start a new session with /new."

// dataUseRefused reports whether a compaction failure was caused by a provider data policy restriction.
func dataUseRefused(failure string) bool {
	return strings.Contains(failure, string(provider.ReasonDataPolicy))
}

// feedback formats the result summary and warnings after a manual compaction.
func (a *Agent) feedback(profile string, done compressed, before, after int, focus string) string {
	result := done.result
	if result == nil {
		result = &contexts.Result{}
	}
	countBefore, countAfter := len(done.before), len(done.after)
	unchanged := !done.stored
	dataUse := result.Aborted && dataUseRefused(result.Failure)
	var headline, note string
	switch {
	case done.reason == "refused":
		headline = fmt.Sprintf("Skipped summary because the generated summary was longer than the original messages. All %s were preserved.",
			strs.Count(countBefore, "message"))
	case dataUse:
		headline = fmt.Sprintf("Summarizing was skipped. All %s were preserved.", strs.Count(countBefore, "message"))
		note = dataUseNote
	case result.Aborted:
		headline = fmt.Sprintf("Summary failed, so nothing changed. All %s were preserved.", strs.Count(countBefore, "message"))
	case result.Fallback && done.stored:
		dropped := cmp.Or(result.Dropped, max(countBefore-countAfter, 0))
		headline = fmt.Sprintf("Summary failed, so icebath inserted a short placeholder and removed %s.", strs.Count(dropped, "message"))
		note = fmt.Sprintf("The session went from %s to %s.", strs.Count(countBefore, "message"), strs.Number(float64(countAfter)))
	case done.reason == "failed":
		headline = fmt.Sprintf("Summary was generated but could not be saved, so nothing changed. All %s were preserved.", strs.Count(countBefore, "message"))
	case done.reason == "aborted" && done.result == nil:
		headline = fmt.Sprintf("Skipped summary because continuation sessions could not be read. All %s were preserved.",
			strs.Count(countBefore, "message"))
	case done.reason == "rotated" && !done.stored:
		headline = fmt.Sprintf("Skipped summary because another summary already rotated this session. All %s were preserved.",
			strs.Count(countBefore, "message"))
	case unchanged:
		headline = fmt.Sprintf("Nothing changed. The session still has %s.", strs.Count(countBefore, "message"))
	default:
		headline = fmt.Sprintf("Summarized %s into %s.", strs.Count(countBefore, "message"), strs.Number(float64(countAfter)))
		if countAfter < countBefore && after > before {
			note = "Fewer messages can still use more tokens because summaries are dense."
		}
	}
	tokens := "The request went from about " + strs.Thousands(before) + " to about " + strs.Thousands(after) + " tokens."
	if unchanged && after == before || done.reason == "refused" {
		tokens = "The request is still about " + strs.Thousands(before) + " tokens."
	}
	lines := []string{headline}
	if focus != "" {
		lines = append(lines, "The summary focused on “"+focus+"”.")
	}
	lines = append(lines, tokens)
	if note != "" {
		lines = append(lines, note)
	}
	// Data-policy refusals already explain why, so retrying will not help.
	if failure := strings.TrimSpace(result.Failure); failure != "" && (result.Aborted || result.Fallback) && !dataUse {
		lines = append(lines, "Reason: "+strs.Full(maskedFailure(profile, failure)))
	}
	switch {
	case dataUse:
	case result.Aborted:
		lines = append(lines, "Type /compress to try again, /new for a new session, or check the summary model with /settings summaries.")
	case done.reason == "failed" || done.reason == "aborted" && done.result == nil:
		lines = append(lines, "Type /compress to try again.")
	case result.AuxModel != "":
		lines = append(lines, fmt.Sprintf("Summary model `%s` failed, so the main model made the summary and nothing was lost. Check the summary model "+
			"in /settings summaries.", result.AuxModel))
		if result.AuxFailure != "" {
			lines = append(lines, "Reason: "+strs.Full(maskedFailure(profile, result.AuxFailure)))
		}
	}
	return strings.Join(lines, "\n")
}

// Empty-state and throughput disclaimers for /context.
const (
	emptyContext   = "Nothing is in the context window yet. Send a message first."
	throughputNote = "_These count every call, not the context size, because each call sends the context again._"
)

// categoryKind maps a context category ID to its display label and grid glyph.
type categoryKind struct{ id, label, glyph string }

// conversationCategory is the default category ID for session messages.
const conversationCategory = "conversation"

// categories defines the ordered context breakdown categories and their grid glyphs.
var categories = []categoryKind{
	{"system_prompt", "System prompt", "■"},
	{"tool_definitions", "Tools", "▣"},
	{"rules", "Rules", "▩"},
	{"skills", "Skills", "▤"},
	{"mcp", "MCP tools", "▥"},
	{"subagent_definitions", "Subagents", "▦"},
	{"memory", "Memory", "▧"},
	{conversationCategory, "Messages", "▨"},
}

const (
	freeGlyph   = "·"
	gridColumns = 20
	gridRows    = 5
	// Max rows displayed per table in /context all.
	tableRows = 15
)

// Context formats the session's detailed context window usage for /context.
func (a *Agent) Context(ctx context.Context, id, argument string) (string, error) {
	view, err := a.ContextView(ctx, id, strings.EqualFold(strings.TrimSpace(argument), "all"))
	if err != nil {
		return "", err
	}
	return view.GetText(), nil
}

// contextShown stores auxiliary metadata used to render /context text.
type contextShown struct {
	r       *run
	session *sessionsv1.Session
	// Active context engine and status, or nil.
	engine contexts.Engine
	status contexts.Status
	// Exact tokenizer used for all categories (or ""), and the model's tokenizer (or "").
	by, tokenizer string
	// Message count and whether /context all tables are included.
	messages int
	expanded bool
}

// contextText renders the /context command output from a ContextViewResponse.
func (a *Agent) contextText(view *agentv1.ContextViewResponse, shown contextShown) string {
	used, window, estimated := int(view.GetUsed()), int(view.GetMax()), int(view.GetEstimatedTotal())
	// Append context file status lines at the end of every view.
	var files []string
	sources := make([]prompt.Source, 0, len(view.GetContextFiles()))
	for _, f := range view.GetContextFiles() {
		sources = append(sources, prompt.Source{Label: f.GetLabel(), Path: f.GetPath(), Chars: int(f.GetChars()), Tokens: int(f.GetTokens()),
			Status: prompt.SourceStatus(f.GetStatus())})
	}
	if lines := prompt.SourceLines(sources); len(lines) > 0 {
		files = append([]string{""}, lines...)
	}
	if used <= 0 && shown.messages == 0 {
		return strings.Join(append([]string{emptyContext}, files...), "\n")
	}
	mark := ""
	if view.GetEstimated() {
		mark = "about "
	}
	if window <= 0 {
		return strings.Join(append(a.unwindowed(view, shown, used, estimated, mark), files...), "\n")
	}
	filled := int(math.RoundToEven(float64(used) / float64(window) * 24))
	filled = min(max(filled, 0), 24)
	lines := []string{"**Context window**", ""}
	if model := view.GetModel(); model != "" {
		lines = append(lines, "Model: `"+model+"`")
	}
	// This formats the usage bar with blank lines before and after.
	size := "Window: " + strs.Thousands(window) + " tokens"
	switch view.GetWindowMarker() {
	case models.MarkerPinned:
		size += ", pinned by your settings"
	case models.MarkerFallback:
		size += ", " + notPublished + " for this model, using assumed size"
	}
	lines = append(lines, size,
		fmt.Sprintf("In use: %s%s of %s tokens, %d%%", mark, strs.Thousands(used), strs.Thousands(window), view.GetPercent()), "",
		strings.Repeat("█", filled)+strings.Repeat("░", 24-filled), "", "Room left: "+mark+strs.Thousands(max(0, window-used))+" tokens", "")
	if status := shown.status; shown.engine != nil {
		if threshold := status.Threshold; threshold > 0 {
			percent := fmt.Sprintf("%.0f", status.Percent*100)
			if used >= threshold {
				lines = append(lines, fmt.Sprintf("**Past compaction threshold: %s tokens (%s%%)**", strs.Thousands(threshold), percent))
			} else {
				lines = append(lines, fmt.Sprintf("Compaction threshold: %s tokens (%s%%), %s%s tokens remaining", strs.Thousands(threshold), percent, mark,
					strs.Thousands(threshold-used)))
			}
		}
		lines = append(lines, "Summaries in this session: "+strs.Number(float64(status.Compressions)))
		if status.Compressions > 0 {
			lines = append(lines, fmt.Sprintf("Last summary freed %.0f%% of the context.", status.Savings))
		}
		if status.Blocked != "" {
			lines = append(lines, "Summarizing is paused "+heldOff(status.Blocked)+".")
		}
		lines = append(lines, status.Lines...)
	}
	shown.r.mu.Lock()
	spent := shown.r.spent
	shown.r.mu.Unlock()
	if total := shown.session.GetUsage(); total != nil && total.GetApiCalls() > 0 {
		input := total.GetInput() + total.GetCacheRead() + total.GetCacheWrite()
		lines = append(lines, "", "Session totals over "+strs.Count(int(total.GetApiCalls()), "model call"),
			fmt.Sprintf("Input %s · Output %s · Reasoning %s tokens", strs.Thousands(input), strs.Thousands(total.GetOutput()), strs.Thousands(total.GetReasoning())),
			"Total billed: "+strs.Thousands(input+total.GetOutput())+" tokens", throughputNote)
	} else if spent.calls > 0 {
		lines = append(lines, "", "Session totals over "+strs.Count(spent.calls, "model call"),
			fmt.Sprintf("Input %s · Output %s · Reasoning %s tokens", strs.Thousands(spent.Prompt()), strs.Thousands(spent.Output), strs.Thousands(spent.Reasoning)),
			"Total billed: "+strs.Thousands(spent.Prompt()+spent.Output)+" tokens", throughputNote)
	}
	lines = append(lines, "")
	lines = append(lines, grid(view.GetCategories(), window)...)
	if shown.by != "" {
		lines = append(lines, "", "Usage by category")
	} else {
		lines = append(lines, "", "Estimated usage by category")
	}
	width := utf8.RuneCountInString("Free space")
	for _, part := range view.GetCategories() {
		width = max(width, utf8.RuneCountInString(part.GetLabel()))
	}
	row := func(glyph, label string, tokens int, share float64) string {
		return fmt.Sprintf("%s %-*s %9s tokens %5.1f%%", glyph, width, label, strs.Thousands(tokens), share)
	}
	for _, part := range view.GetCategories() {
		tokens := int(part.GetTokens())
		lines = append(lines, row(glyphOf(part.GetId()), part.GetLabel(), tokens, float64(tokens)/float64(window)*100))
	}
	free := max(0, window-estimated)
	parts := "Categories use icebath estimates."
	if shown.by != "" {
		parts = "Categories use the model tokenizer (" + shown.by + ")."
	}
	lines = append(lines, row(freeGlyph, "Free space", free, float64(free)/float64(window)*100), "",
		fmt.Sprintf("Context window: %s%s of %s tokens, %d%%", mark, strs.Thousands(used), strs.Thousands(window), view.GetPercent()),
		"Total usage is from "+sourceWords(view.GetSource(), view.GetEstimated(), shown.tokenizer)+". "+parts)
	if line := a.contextLine(shown.r); line != "" {
		lines = append(lines, line)
	}
	if shown.expanded {
		lines = append(lines, costLines(view.GetToolsets(), view.GetSkills())...)
	} else {
		lines = append(lines, "", "Type /context all to see what each skill and group of tools costs.")
	}
	return strings.Join(append(lines, files...), "\n")
}

// unwindowed renders /context when the model's context window size is unknown.
func (a *Agent) unwindowed(view *agentv1.ContextViewResponse, shown contextShown, used, estimated int, mark string) []string {
	lines := []string{"**Context window**", ""}
	if model := view.GetModel(); model != "" {
		lines = append(lines, "Model: `"+model+"`")
	}
	lines = append(lines, "Window: "+notPublished+" for this model (shares are relative to total estimated usage)",
		"In use: "+mark+strs.Thousands(max(used, 0))+" tokens", "")
	if shown.by != "" {
		lines = append(lines, "Usage by category")
	} else {
		lines = append(lines, "Estimated usage by category")
	}
	width := 0
	for _, part := range view.GetCategories() {
		width = max(width, utf8.RuneCountInString(part.GetLabel()))
	}
	for _, part := range view.GetCategories() {
		tokens, share := int(part.GetTokens()), 0.0
		if estimated > 0 {
			share = float64(tokens) / float64(estimated) * 100
		}
		lines = append(lines, fmt.Sprintf("%s %-*s %9s tokens %5.1f%%", glyphOf(part.GetId()), width, part.GetLabel(), strs.Thousands(tokens), share))
	}
	parts := "Categories use icebath estimates."
	if shown.by != "" {
		parts = "Categories use the model tokenizer (" + shown.by + ")."
	}
	lines = append(lines, "", "Total usage is from "+sourceWords(view.GetSource(), view.GetEstimated(), shown.tokenizer)+". "+parts)
	if line := a.contextLine(shown.r); line != "" {
		lines = append(lines, line)
	}
	if shown.expanded {
		return append(lines, costLines(view.GetToolsets(), view.GetSkills())...)
	}
	return append(lines, "", "Type /context all to see what each skill and group of tools costs.")
}

// sourceWords returns the usage source phrase following "from ".
func sourceWords(source string, estimated bool, tokenizer string) string {
	switch {
	case source == sourceProvider:
		return "the provider"
	case source == sourceProviderPlus && (estimated || tokenizer == ""):
		return "the provider, with newer messages estimated"
	case source == sourceProviderPlus:
		return "the provider, with newer messages counted by the model tokenizer (" + tokenizer + ")"
	case estimated || tokenizer == "":
		return "icebath's estimate"
	}
	return "the model tokenizer (" + tokenizer + ")"
}

// category represents a single context breakdown bucket.
type category struct {
	id, label, glyph string
	tokens           int
}

// glyphOf returns the display glyph for a category ID.
func glyphOf(id string) string {
	if at := slices.IndexFunc(categories, func(c categoryKind) bool { return c.id == id }); at >= 0 {
		return categories[at].glyph
	}
	return "▪"
}

// sectionCategory maps a system prompt section name to its context category.
func sectionCategory(section prompt.Section) string {
	name := strings.ToLower(section.Name)
	switch {
	case name == "context files" || strings.Contains(name, "rules") || name == "coding instructions":
		return "rules"
	case strings.Contains(name, "skill"):
		return "skills"
	case strings.Contains(name, "memory") || strings.Contains(name, "user profile"):
		return "memory"
	}
	return "system_prompt"
}

// grid renders the 20x5 token occupancy grid across categories.
func grid(parts []*agentv1.ContextCategory, window int) []string {
	total := gridColumns * gridRows
	var cells []string
	for _, part := range parts {
		n := int(math.RoundToEven(float64(part.GetTokens()) / float64(window) * float64(total)))
		if n == 0 && part.GetTokens() > 0 {
			n = 1
		}
		for range n {
			cells = append(cells, glyphOf(part.GetId()))
		}
	}
	cells = cells[:min(len(cells), total)]
	for len(cells) < total {
		cells = append(cells, freeGlyph)
	}
	rows := make([]string, gridRows)
	for i := range gridRows {
		rows[i] = strings.Join(cells[i*gridColumns:(i+1)*gridColumns], " ")
	}
	return rows
}

// costLines formats top toolset and skill token breakdown tables for /context all.
func costLines(toolsets []*agentv1.ContextToolsetCost, skills []*agentv1.ContextSkillCost) []string {
	var lines []string
	table := func(title string, rows []string) {
		if len(rows) == 0 {
			return
		}
		lines = append(append(lines, "", title), rows[:min(len(rows), tableRows)]...)
		if len(rows) > tableRows {
			lines = append(lines, "  And "+strs.Number(float64(len(rows)-tableRows))+" more.")
		}
	}
	// Each name column is sized to the widest displayed entry.
	setWidth := 0
	for _, set := range toolsets[:min(len(toolsets), tableRows)] {
		setWidth = max(setWidth, utf8.RuneCountInString(set.GetToolset()))
	}
	var rows []string
	for _, set := range toolsets {
		rows = append(rows, fmt.Sprintf("  %-*s %9s %8s tokens", setWidth, set.GetToolset(), strs.Count(int(set.GetTools()), "tool"),
			strs.Thousands(int(set.GetSchemaTokens()))))
	}
	table("Toolsets by schema token cost (largest first)", rows)
	skillWidth := 0
	for _, s := range skills[:min(len(skills), tableRows)] {
		skillWidth = max(skillWidth, utf8.RuneCountInString(s.GetName()))
	}
	rows = nil
	for _, s := range skills {
		line := fmt.Sprintf("  %-*s listed %6s", skillWidth, s.GetName(), strs.Thousands(int(s.GetIndexTokens())))
		if s.GetSkillTokens() > 0 {
			line += fmt.Sprintf("  loaded %8s tokens", strs.Thousands(int(s.GetSkillTokens())))
		}
		rows = append(rows, line)
	}
	table("Skills by token cost (largest first). 'Listed' is index cost, and 'loaded' is full content cost once loaded.", rows)
	return lines
}

// compactQueued reports whether a manual compaction is pending in the queue.
func (r *run) compactQueued() bool {
	return slices.ContainsFunc(r.queue, func(q queued) bool { return q.compact != nil })
}

// contextLines formats context summary lines for /status.
func (a *Agent) contextLines(r *run) string {
	engine := a.contexts.Engine(r.sessionID())
	if engine == nil {
		return ""
	}
	status := engine.Status()
	var out strings.Builder
	if status.Window > 0 && status.Threshold > 0 {
		fmt.Fprintf(&out, "- **Context window** %s tokens, summarized at %s, %.0f%%\n", strs.Thousands(status.Window), strs.Thousands(status.Threshold),
			status.Percent*100)
	}
	if status.Compressions > 0 {
		fmt.Fprintf(&out, "- **Summaries** %s (last freed %.0f%%)\n", strs.Number(float64(status.Compressions)), status.Savings)
	}
	if status.Blocked != "" {
		fmt.Fprintf(&out, "- **Summarizing** Paused %s\n", heldOff(status.Blocked))
	}
	r.mu.Lock()
	queued := r.compactQueued()
	running := r.cx.running
	r.mu.Unlock()
	switch {
	case running:
		out.WriteString("- **Summarizing** Now\n")
	case queued:
		out.WriteString("- **Summarizing** Queued\n")
	}
	if !a.settings(r).GetBool(contextsconfig.Enabled) {
		out.WriteString("- **Shorten long sessions** Off\n")
	}
	return out.String()
}
