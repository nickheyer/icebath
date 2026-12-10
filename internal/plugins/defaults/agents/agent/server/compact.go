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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentprompt "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Fewest messages a compression asked for by the user works on
const manualMinimum = 4

// Compression the user asked for, run as the session's next piece of work
type compactJob struct {
	focus      string
	aggressive bool
	// Exchanges at the end kept whole, 0 for the whole session
	keep int
}

// Arguments of /compress: whether to preview, whether to keep only the last exchange under the shortest summary, the exchanges kept whole
// when only the start of the session is compressed, and what the summary should keep above all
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

// Keep count of the argument, between one and the ceiling, digits of any script read as their values. The default when it is no number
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

// Compresses the session now, as the session's next piece of work, or shows what that would do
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
	// The user asked for it, so what the queue held goes after it
	r.release()
	r.push(queued{compact: &compactJob{focus: focus, aggressive: aggressive, keep: keep}})
	if r.busy {
		return "Summarizing is queued. It runs when the current reply finishes.", nil
	}
	return "", a.kick(r)
}

// What a compression would cover, without changing anything
func (a *Agent) preview(ctx context.Context, r *run, keep int, focus string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return "", err
	}
	// The preview counts what the compression itself would take: every message of the session, and the request they go out in
	_, route, _ := a.currentBy(r, a.viewing(r))
	weigh := a.weigher(ctx, r, store, a.settings(r), route)
	head, tail := history, []*sessionsv1.Message(nil)
	if keep > 0 {
		head, tail = splitKeep(history, keep)
	}
	lines := []string{"This is a preview, and nothing was changed.", fmt.Sprintf("It would summarize %s out of %s, and the request now takes about %s tokens.",
		strs.Number(float64(len(head))), strs.Count(len(history), "message"), strs.Thousands(weigh(history)))}
	switch {
	case keep > 0 && len(tail) > 0:
		lines = append(lines, fmt.Sprintf("Your last %s and the replies to them stay whole, %s in all.", strs.Count(keep, "message"),
			strs.Count(len(tail), "message")))
	case keep > 0:
		lines = append(lines, "Keeping that many would keep everything, so the whole session would be summarized.")
	}
	if focus != "" {
		lines = append(lines, "The summary would focus on “"+focus+"”.")
	}
	lines = append(lines, "Type the command again without --preview to summarize.")
	return strings.Join(lines, "\n"), nil
}

// Refusal of a route whose provider keeps the session's messages itself while Require a checkpoint is on: the provider compacts it on
// its own side with no checkpoint first, so the session neither runs nor is compacted there, alpha's fail closed rule for the Codex app
// server. nil for any other route or with the setting off
func (a *Agent) uncheckpointed(settings *config.Config, route provider.Route) error {
	if !settings.GetBool(contextsconfig.CheckpointRequired) || !a.transports.Holds(route) {
		return nil
	}
	return fmt.Errorf("%s stores this session's messages itself and summarizes them without a checkpoint, so it can't run while Require a "+
		"checkpoint is on. Turn Require a checkpoint off in /settings, or pick a model from another provider with /model.", route.Provider)
}

// Runs a compression the user asked for under the session's turn, telling them what came of it
func (a *Agent) compactNow(ctx context.Context, r *run, job *compactJob) error {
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
	// A provider that keeps the session's messages itself compacts them on its own side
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
		return errors.New("This session can't be summarized, because no way of summarizing is set up. Check Method with /settings long sessions.")
	}
	history, err := store.Messages(ctx, env.Session, sessions.Model)
	if err != nil {
		return err
	}
	if len(history) < manualMinimum {
		a.tell(r, fmt.Sprintf("There is too little to summarize yet. A session needs at least %d messages first.", manualMinimum))
		return nil
	}
	if !engine.Compressible(history) && job.keep == 0 && !job.aggressive {
		a.tell(r, "There is nothing to summarize yet, because every message is still among those always kept. First messages kept and Last "+
			"messages kept, which /settings messages kept changes, set how many.")
		return nil
	}
	// The request before and after is weighed with the same prompt, tools and prices, so the two sizes compare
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
		a.tell(r, "Nothing was summarized because the session's messages changed during the summary. Try again.")
		return nil
	case "saturated":
		a.tell(r, "Nothing was summarized, because too many summaries are running right now. Try again shortly.")
		return nil
	case "timeout":
		return nil
	}
	switch {
	// Another summary moved the session on and the run took its continuation: what the session holds now is what the summary came to
	case done.reason == "rotated" && done.stored:
		now, err := store.Messages(ctx, r.sessionID(), sessions.Model)
		if err != nil {
			return err
		}
		done.before, done.after = history, now
	// An attempt that ended before it read the session changed nothing of what was read here
	case done.before == nil:
		done.before, done.after = history, history
	}
	after := weigh(done.after)
	a.settle(r, settings)
	a.tell(r, a.feedback(settings.Profile(), done, before, after, job.focus))
	return nil
}

// weigher returns what weighs a request of messages as a compression the user asked for sizes the session before and after (upstream
// estimate_request_tokens): the messages with the system prompt and the tool definitions the requests carry, at the prices the run holds
// now. The prompt is the one a turn of the run built, otherwise the one the store keeps from the session's last turn, and the tools those of
// the request the run sent last. No messages weigh nothing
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
		if text, err := store.SystemPrompt(ctx, r.sessionID()); err == nil {
			head.text = text
		}
		head.prefill, _ = agentprompt.Prefill(settings, r.shell())
		head.overlay = agentprompt.Overlay(settings, r.shell())
		if c := r.subagent(); c != nil {
			head.overlay = c.prompt
		}
	}
	start := head.messages(route, route)
	var definitions []map[string]any
	if last != nil && last.request != nil {
		definitions = last.request.Tools
	}
	return func(messages []*sessionsv1.Message) int {
		if len(messages) == 0 {
			return 0
		}
		return requestTokens(p, noted(start, messages), sent(messages), definitions)
	}
}

// What a summary that another one holds off stands in for the holder of the summary lock in the session's deferral, when that holder
// can't be read
const unreadHolder = "another compression for this session"

// Holder of the summary lock that held off the session's last compression, empty when it could not be read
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

// What the user is told of a compression they asked for that another summary's lock held off: who holds it where that is known. Where it
// is not, the lock may still be held or its check may have failed
func lockNotice(holder string) string {
	if holder != "" {
		return "Another summary of this session is already running, held by " + holder + ". Wait for it to finish."
	}
	return "Nothing was summarized, because this session's summary lock could not be taken. Another summary may still be running, or the " +
		"lock could not be checked. Try again shortly."
}

// Why a summary of a session that holds a result from a connected app was not made, and what to do about it
const dataUseNote = "The summary model may train on your data, and this session holds a result from a connected app, so nothing was " +
	"summarized. Pick a summary model that does not train on your data with /settings summaries, or start a new session with /new."

// Whether a summary failed because its model may not receive the data the session holds. The failure text leads with the reason, so a cut
// of its length keeps it
func dataUseRefused(failure string) bool {
	return strings.Contains(failure, string(provider.ReasonDataPolicy))
}

// Headline, size and notes shown after a compression the user asked for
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
		headline = fmt.Sprintf("Nothing was summarized, because the summary came out longer than the messages it would replace. All %s are kept.",
			strs.Count(countBefore, "message"))
	case dataUse:
		headline = fmt.Sprintf("Summarizing was skipped. All %s are kept.", strs.Count(countBefore, "message"))
		note = dataUseNote
	case result.Aborted:
		headline = fmt.Sprintf("The summary failed, so nothing changed. All %s are kept.", strs.Count(countBefore, "message"))
	case result.Fallback && done.stored:
		dropped := cmp.Or(result.Dropped, max(countBefore-countAfter, 0))
		headline = fmt.Sprintf("The summary failed, so icebath kept a short stand-in in its place and removed %s.", strs.Count(dropped, "message"))
		note = fmt.Sprintf("The session went from %s to %s.", strs.Count(countBefore, "message"), strs.Number(float64(countAfter)))
	case done.reason == "failed":
		headline = fmt.Sprintf("The summary was made but could not be saved, so nothing changed. All %s are kept.", strs.Count(countBefore, "message"))
	case done.reason == "aborted" && done.result == nil:
		headline = fmt.Sprintf("Nothing was summarized, because the sessions this one continues into could not be read. All %s are kept.",
			strs.Count(countBefore, "message"))
	case done.reason == "rotated" && !done.stored:
		headline = fmt.Sprintf("Nothing was summarized, because another summary already moved this session on. All %s are kept.",
			strs.Count(countBefore, "message"))
	case unchanged:
		headline = fmt.Sprintf("Nothing changed. The session still has %s.", strs.Count(countBefore, "message"))
	default:
		headline = fmt.Sprintf("Summarized %s into %s.", strs.Count(countBefore, "message"), strs.Number(float64(countAfter)))
		if countAfter < countBefore && after > before {
			note = "Fewer messages can still mean more tokens, because summaries are dense."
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
	// The note of a summary the data use held off says why, and retrying would not help
	if failure := strings.TrimSpace(result.Failure); failure != "" && (result.Aborted || result.Fallback) && !dataUse {
		lines = append(lines, "Reason: "+strs.Full(maskedFailure(profile, failure)))
	}
	switch {
	case dataUse:
	case result.Aborted:
		lines = append(lines, "⚠ Type /compress to try again, /new for a new session, or check the summary model with /settings summaries.")
	case done.reason == "failed" || done.reason == "aborted" && done.result == nil:
		lines = append(lines, "⚠ Type /compress to try again.")
	case result.AuxModel != "":
		lines = append(lines, fmt.Sprintf("⚠ The summary model `%s` failed, so your main model made the summary and nothing was lost. Check its model "+
			"with /settings summaries.", result.AuxModel))
		if result.AuxFailure != "" {
			lines = append(lines, "Reason: "+strs.Full(maskedFailure(profile, result.AuxFailure)))
		}
	}
	return strings.Join(lines, "\n")
}

// Lines of the context view that say nothing is there yet, and what its totals count
const (
	emptyContext   = "Nothing is in the context window yet. Send a message first."
	throughputNote = "_These count every call, not the context size, because each call sends the context again._"
)

// A category of the context view: its id, what a user calls it and its glyph
type categoryKind struct{ id, label, glyph string }

// The category of the session's messages, which a view always reports, as a session always has them
const conversationCategory = "conversation"

// Glyphs of the categories of the context view, in their order, and of the free part of the window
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
	// Rows each table of what the toolsets and the skills cost shows, the view keeping every row
	tableRows = 15
)

// The context window of the session in detail: how full it is, when it compresses, what compressions did, what the calls took and what
// takes up the window. With all, what each toolset and skill costs
func (a *Agent) Context(ctx context.Context, id, argument string) (string, error) {
	view, err := a.ContextView(ctx, id, strings.EqualFold(strings.TrimSpace(argument), "all"))
	if err != nil {
		return "", err
	}
	return view.GetText(), nil
}

// What the text of a view of the context is written from besides its numbers
type contextShown struct {
	r       *run
	session *sessionsv1.Session
	// The engine that keeps the session's context and what it says of it, nil without one
	engine contexts.Engine
	status contexts.Status
	// Tokenizer that counted every category, empty where any is estimated, and the one the route's model counts with, empty where none does
	by, tokenizer string
	// Messages of the session, and whether the view tells what each toolset and skill costs
	messages int
	expanded bool
}

// The context window of the session as /context writes it from the view: how full it is, when it compresses, what compressions did, what
// the calls took and what takes up the window, and with all what each toolset and skill costs
func (a *Agent) contextText(view *agentv1.ContextViewResponse, shown contextShown) string {
	used, window, estimated := int(view.GetUsed()), int(view.GetMax()), int(view.GetEstimatedTotal())
	// The context files the session's prompt looks for end every view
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
	// The bar is a line drawn in blocks, a blank line apart from the words above and under it
	size := "Window: " + strs.Thousands(window) + " tokens"
	switch view.GetWindowMarker() {
	case models.MarkerPinned:
		size += ", pinned by your settings"
	case models.MarkerFallback:
		size += ", " + notPublished + " for this model, so icebath assumes this size"
	}
	lines = append(lines, size,
		fmt.Sprintf("In use: %s%s of %s tokens, %d%%", mark, strs.Thousands(used), strs.Thousands(window), view.GetPercent()), "",
		strings.Repeat("█", filled)+strings.Repeat("░", 24-filled), "", "Room left: "+mark+strs.Thousands(max(0, window-used))+" tokens", "")
	if status := shown.status; shown.engine != nil {
		if threshold := status.Threshold; threshold > 0 {
			percent := fmt.Sprintf("%.0f", status.Percent*100)
			if used >= threshold {
				lines = append(lines, fmt.Sprintf("⚠ **Past the point where the session is summarized: %s tokens, %s%%**", strs.Thousands(threshold), percent))
			} else {
				lines = append(lines, fmt.Sprintf("Summarized at: %s tokens, %s%%, %s%s tokens from now", strs.Thousands(threshold), percent, mark,
					strs.Thousands(threshold-used)))
			}
		}
		lines = append(lines, "Summaries in this session: "+strs.Number(float64(status.Compressions)))
		if status.Compressions > 0 {
			lines = append(lines, fmt.Sprintf("The last summary freed %.0f%% of the context.", status.Savings))
		}
		if status.Blocked != "" {
			lines = append(lines, "Summarizing is held off "+heldOff(status.Blocked)+".")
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
	parts := "The categories are icebath's estimates."
	if shown.by != "" {
		parts = "The categories are counted with the model's own tokenizer, " + shown.by + "."
	}
	lines = append(lines, row(freeGlyph, "Free space", free, float64(free)/float64(window)*100), "",
		fmt.Sprintf("Context window: %s%s of %s tokens, %d%%", mark, strs.Thousands(used), strs.Thousands(window), view.GetPercent()),
		"In use is counted by "+sourceWords(view.GetSource(), view.GetEstimated(), shown.tokenizer)+". "+parts)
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

// The view of a session whose model's window is not known: how much is in use, and what takes it up by category, each category's share
// taken of what the categories hold together
func (a *Agent) unwindowed(view *agentv1.ContextViewResponse, shown contextShown, used, estimated int, mark string) []string {
	lines := []string{"**Context window**", ""}
	if model := view.GetModel(); model != "" {
		lines = append(lines, "Model: `"+model+"`")
	}
	lines = append(lines, "Window: "+notPublished+" for this model, so each category's share is of what they hold together",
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
	parts := "The categories are icebath's estimates."
	if shown.by != "" {
		parts = "The categories are counted with the model's own tokenizer, " + shown.by + "."
	}
	lines = append(lines, "", "In use is counted by "+sourceWords(view.GetSource(), view.GetEstimated(), shown.tokenizer)+". "+parts)
	if line := a.contextLine(shown.r); line != "" {
		lines = append(lines, line)
	}
	if shown.expanded {
		return append(lines, costLines(view.GetToolsets(), view.GetSkills())...)
	}
	return append(lines, "", "Type /context all to see what each skill and group of tools costs.")
}

// What counted the size of the context a view shows, to follow "counted by": the provider, the provider with the messages since its count
// estimated or counted with the model's own tokenizer, or here alone with that tokenizer or as icebath estimates it
func sourceWords(source string, estimated bool, tokenizer string) string {
	switch {
	case source == sourceProvider:
		return "the provider"
	case source == sourceProviderPlus && (estimated || tokenizer == ""):
		return "the provider, with newer messages estimated"
	case source == sourceProviderPlus:
		return "the provider, with newer messages counted with the model's own tokenizer, " + tokenizer
	case estimated || tokenizer == "":
		return "icebath's estimate"
	}
	return "the model's own tokenizer, " + tokenizer
}

// One category of what takes up the window
type category struct {
	id, label, glyph string
	tokens           int
}

// Glyph of the category of the id
func glyphOf(id string) string {
	if at := slices.IndexFunc(categories, func(c categoryKind) bool { return c.id == id }); at >= 0 {
		return categories[at].glyph
	}
	return "▪"
}

// Category of the window a section of the system prompt counts under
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

// Grid of the window, each cell a twentieth of a row, filled by category in order and free after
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

// Tables of what each toolset's schemas and each skill the session can load cost, largest first, each showing its first rows and how many
// more it has. A skill whose SKILL.md could not be read shows what it costs listed alone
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
	// Each name column takes its longest name's width among the rows shown, so every name shows whole and the numbers line up after it
	setWidth := 0
	for _, set := range toolsets[:min(len(toolsets), tableRows)] {
		setWidth = max(setWidth, utf8.RuneCountInString(set.GetToolset()))
	}
	var rows []string
	for _, set := range toolsets {
		rows = append(rows, fmt.Sprintf("  %-*s %9s %8s tokens", setWidth, set.GetToolset(), strs.Count(int(set.GetTools()), "tool"),
			strs.Thousands(int(set.GetSchemaTokens()))))
	}
	table("Groups of tools by what their descriptions cost, largest first", rows)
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
	table("Skills by cost, largest first. Listed is what a skill always costs in the list of skills, loaded is what it costs once the "+
		"agent loads it.", rows)
	return lines
}

// Whether a compression the user asked for is waiting in the queue, for /status
func (r *run) compactQueued() bool {
	return slices.ContainsFunc(r.queue, func(q queued) bool { return q.compact != nil })
}

// Lines of /status about the context: the window, the trigger and the compressions so far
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
		fmt.Fprintf(&out, "- **Summaries** %s, the last freed %.0f%%\n", strs.Number(float64(status.Compressions)), status.Savings)
	}
	if status.Blocked != "" {
		fmt.Fprintf(&out, "- **Summarizing** Held off %s\n", heldOff(status.Blocked))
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
