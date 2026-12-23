package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// feasibility verifies that the summary model's context window can handle the compression threshold, lowering threshold if needed.
// Releases c.mu while resolving the auxiliary route and measuring its context window.
func (c *compressor) feasibility(ctx context.Context, env *contexts.Env) error {
	c.mu.Lock()
	for c.probing != nil {
		running, started := c.probing, c.prober
		c.mu.Unlock()
		select {
		case <-running:
		case <-started:
			// If the check's starter was cancelled, abandon that probe so this caller can run a fresh check.
			c.mu.Lock()
			if c.probing == running {
				c.probing, c.prober, c.feasible = nil, nil, false
				c.probe++
			}
			c.mu.Unlock()
		case <-ctx.Done():
			return ctx.Err()
		}
		c.mu.Lock()
	}
	if c.feasible || !c.s.enabled || env == nil || env.Aux == nil {
		c.mu.Unlock()
		return nil
	}
	c.feasible = true
	probe, running := c.probe, make(chan struct{})
	c.probing, c.prober = running, ctx.Done()
	main, mainWindow := c.route, c.window
	c.mu.Unlock()
	defer c.deliver()
	route, err := env.Aux.Route(ctx, Task)
	window := 0
	if err == nil {
		window = max(env.Config.GetInt("auxiliary."+Task+"."+AuxWindow), 0)
		switch {
		case window > 0:
		case strings.EqualFold(route.Model, main.Model) &&
			(main.BaseURL == "" || strings.TrimRight(route.BaseURL, "/") == strings.TrimRight(main.BaseURL, "/")):
			window = mainWindow
		case env.Measure != nil:
			window = env.Measure(ctx, route)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.probing == running {
		c.probing, c.prober = nil, nil
	}
	close(running)
	// Ignore stale probe results if the route changed or another caller took over.
	if c.probe != probe {
		return nil
	}
	// Do not record a feasibility verdict if the caller cancelled.
	if ctx.Err() != nil {
		c.feasible = false
		return ctx.Err()
	}
	if err != nil {
		configured := strings.TrimSpace(env.Config.GetString("auxiliary." + Task + ".provider"))
		message := "⚠ No helper model is available to summarize long sessions; older messages will be dropped without a summary. Connect a provider " +
			"with /providers or configure a summary model in /settings under Helper models › Summaries."
		if unavailable, ok := errors.AsType[*auxiliary.Unavailable](err); ok {
			// Surface the unavailable provider's error directly to the user.
			message = "⚠ Older messages in long sessions will be dropped without a summary while the summary provider is unavailable. " +
				unavailable.Error()
		} else if configured != "" && configured != "auto" {
			// Show the configured literal provider setting rather than any expanded env variable value.
			named := strings.TrimSpace(cast.ToString(env.Config.Written("auxiliary." + Task + ".provider")))
			message = fmt.Sprintf("⚠ Summary provider %s is unavailable; older messages in long sessions will be dropped without a summary. Re-authenticate "+
				"%s or select another provider in /settings under Helper models › Summaries.", named, named)
		}
		c.say(message)
		log.Warn().Msg("No auxiliary LLM provider available for compression; summaries disabled.")
		return nil
	}
	if window <= 0 {
		c.feasible = false
		return nil
	}
	if window < minimumWindow {
		c.feasible = false
		return fmt.Errorf("Summary model %s supports at most %s tokens, below the %s minimum required for summarization. Select a model with at "+
			"least %s tokens in /settings under Helper models › Summaries, or override Context window there.", route.Model,
			strs.Thousands(window), strs.Thousands(minimumWindow), strs.Thousands(minimumWindow))
	}
	if window < c.threshold {
		c.lower(route.Model, route.Provider, route.BaseURL, window)
	}
	return nil
}

// lower reduces threshold to the summary model's context window and notifies the user.
func (c *compressor) lower(model, provider, base string, window int) {
	old := c.threshold
	c.auxCeiling, c.threshold = window, window
	if c.s.tailMode == contextsconfig.TailLean {
		c.tailBudget = c.computeTailBudget()
	} else {
		c.tailBudget = int(float64(window) * c.s.targetRatio)
	}
	safe := 50
	if c.window != 0 {
		c.percent = float64(window) / float64(c.window)
		safe = int(float64(window) / float64(c.window) * 100)
	}
	recomputed := thresholdTokens(c.window, effectivePercent(c.window, float64(safe)/100), c.reserve)
	label := provider
	if label == "" || label == "auto" {
		label = cmp.Or(base, "auto")
	}
	main := cmp.Or(c.route.Model, "the main model")
	if c.route.Provider != "" {
		main = fmt.Sprintf("%s on %s", main, c.route.Provider)
	}
	message := fmt.Sprintf("⚠ Summary model %s on %s has a %s-token limit, below %s's %s threshold; lowered session threshold to %s tokens.",
		model, label, strs.Thousands(window), main, strs.Thousands(old), strs.Thousands(window))
	if c.window == 0 || recomputed <= window {
		message += fmt.Sprintf("\nTo restore it, select a summary model with at least %s tokens in /settings under Helper models › "+
			"Summaries, or set Start at to %d%% in /settings under Long sessions › Summaries.", strs.Thousands(old), safe)
	} else {
		message += fmt.Sprintf("\nTo restore it, select a summary model with at least %s tokens in /settings under Helper models › "+
			"Summaries. Lowering Start at will not help because %s's %s-token window still triggers at %s tokens (above the summary model's %s).",
			strs.Thousands(old), main, strs.Thousands(c.window), strs.Thousands(recomputed), strs.Thousands(window))
	}
	c.say(message)
	log.Warn().Msgf("Auxiliary compression model %s has %d-token context, below main model threshold %d; lowered session threshold to %d.",
		model, window, old, window)
}

// over reports whether tokens meets or exceeds the compression threshold.
func (c *compressor) over(tokens int) bool {
	return c.threshold > 0 && tokens >= c.threshold
}

// warnNoReclaim logs a deduplicated warning when context exceeds threshold without shrinking.
func (c *compressor) warnNoReclaim(reason string, tokens, before int) {
	if !c.over(tokens) {
		c.reclaimed = ""
		return
	}
	rearm := c.pruneRearm.At(c.imageTokens())
	key := fmt.Sprint(reason, rearm)
	if c.reclaimed == key {
		return
	}
	c.reclaimed = key
	estimate := "n/a"
	if before > 0 {
		estimate = strs.Thousands(before)
	}
	log.Warn().Msgf("Context exceeds compression threshold (~%s of %s tokens) but reclamation did not run: %s (message estimate "+
		"%s, prune rearm %s). Run /compact to compress history.",
		strs.Thousands(tokens), strs.Thousands(c.threshold), reason, estimate, strs.Thousands(rearm))
}

// coldPruneReclaim is the minimum tokens a cold-cache prune must free.
const coldPruneReclaim = 16_000

// weigh returns the total token estimate across messages using the given image token price.
func (c *compressor) weigh(messages []*sessionsv1.Message, image int) int {
	price, total := c.pricerAt(messages, image), 0
	for i := range messages {
		total += price(i)
	}
	return total
}

// Prune demotes old tool outputs to one-line summaries (archiving originals first) when warm/cold cache thresholds are met.
func (c *compressor) Prune(ctx context.Context, env *contexts.Env, messages []*sessionsv1.Message, tokens int, how contexts.Pruning) (
	[]*sessionsv1.Message, int, map[string]any) {
	c.mu.Lock()
	locked := true
	defer func() {
		if locked {
			c.mu.Unlock()
		}
	}()
	if !how.Cold && (c.s.pruneTokens <= 0 || tokens < c.s.pruneTokens) {
		return messages, 0, nil
	}
	if len(messages) <= c.s.protectLast+c.headSize(messages)+1 {
		c.warnNoReclaim("prune:tail_only", tokens, 0)
		return messages, 0, nil
	}
	// Price all prune weights and thresholds using the current image token cost.
	image := c.imageTokens()
	before := c.weigh(messages, image)
	// Skip silently below rearm threshold unless prompt size already exceeds the compaction trigger.
	if !how.Cold && before < c.pruneRearm.At(image) && !c.over(tokens) {
		return messages, 0, nil
	}
	// Require store and config to persist prune state and archive originals.
	if c.store == nil {
		return messages, 0, nil
	}
	if c.session == "" || env == nil || env.Config == nil {
		c.warnNoReclaim("prune:store_cannot_persist", tokens, 0)
		return messages, 0, nil
	}
	// Align the protected tail boundary backward to avoid splitting tool call/result groups.
	boundary := len(messages) - c.s.protectLast
	if boundary > 0 && boundary < len(messages) && isTool(messages[boundary]) {
		boundary = alignBackward(messages, boundary)
	}
	pruned, count := c.pruneResults(messages, len(messages)-boundary, 0, c.s.pruneMinChars)
	pruned, restored, known := how.Running(messages, pruned)
	if !known {
		c.warnNoReclaim("prune:running_turn_unknown", tokens, 0)
		return messages, 0, nil
	}
	if count -= restored; count <= 0 {
		c.warnNoReclaim("prune:nothing_eligible", tokens, 0)
		return messages, 0, nil
	}
	// Warm prunes break prompt cache and must clear pruneMinReclaim (offset by cold credit), floored at coldPruneReclaim.
	gate, minimum := c.s.pruneMinReclaim, coldPruneReclaim
	if c.s.pruneTokens > 0 {
		minimum = min(gate, coldPruneReclaim)
	}
	// Read stored cold credit only when freed falls between minimum and gate, or for cold prunes.
	needs := func(freed int) bool { return !(how.Cold || freed < minimum || freed >= gate) }
	clears := func(freed int, credit contexts.Sized) bool {
		if !needs(freed) {
			return freed >= minimum
		}
		return freed >= max(minimum, gate-credit.At(image))
	}
	store, session := c.store, c.session
	// Snapshot engine generation counters to abort if a compaction or rebind happens while unlocked.
	compressions, rebased := c.compressions, c.rebased
	freed := before - c.weigh(pruned, image)
	// Release c.mu during store reads and archive writes.
	c.mu.Unlock()
	locked = false
	credit, read := contexts.Sized{}, false
	if needs(freed) {
		credit, read = c.coldCredit(ctx, store, session), true
	}
	if !clears(freed, credit) {
		c.mu.Lock()
		locked = true
		c.warnNoReclaim("prune:reclaim_below_minimum", tokens, before)
		return messages, 0, nil
	}
	// Archive originals on disk before replacing them with archive-pointer summaries. The session's tool environment reverts rows whose
	// archive its read_file could not open and names the archive by the path the session sees.
	pruned, written, whole := tools.ArchiveOriginals(toolEnv(env), session, messages, pruned)
	pruned = withPrunedSkillSafety(messages, pruned)
	count -= whole
	c.mu.Lock()
	after := c.weigh(pruned, image)
	c.mu.Unlock()
	reclaimed := max(0, before-after)
	// Track stripped images separately so cold credit reprices with image cost.
	gone := max(0, contexts.Pictures(messages)-contexts.Pictures(pruned))
	if !read && (how.Cold || needs(reclaimed)) {
		credit = c.coldCredit(ctx, store, session)
	}
	c.mu.Lock()
	locked = true
	// Abort if a compaction or session change occurred while unlocked.
	moved := c.compressions != compressions || c.rebased != rebased || c.store != store || c.session != session
	if moved || count <= 0 || !clears(reclaimed, credit) {
		if !moved {
			reason := "prune:reclaim_below_minimum"
			if whole > 0 {
				reason = "prune:archive_write_failed"
			}
			c.warnNoReclaim(reason, tokens, before)
		}
		// Discard archived files for aborted prunes without holding c.mu.
		c.mu.Unlock()
		locked = false
		tools.DiscardArchives(written)
		return messages, 0, nil
	}
	// Cold prunes credit freed tokens toward the next warm prune without advancing pruneRearm; warm prunes advance rearm on commit.
	if how.Cold {
		c.pendingRearm = contexts.Sized{}
		credit = credit.Plus(contexts.Sized{Tokens: reclaimed, Pictures: gone, Image: image}, image)
		return pruned, count, map[string]any{pruneRearmKey: c.pruneRearm, pruneCreditKey: credit}
	}
	// Require growth of max(reclaimed, pruneTokens, gate) before the next warm prune.
	margin, pictures := max(reclaimed, c.s.pruneTokens, gate), contexts.Pictures(pruned)
	if margin == reclaimed {
		pictures += gone
	}
	c.pendingRearm = contexts.Sized{Tokens: after + margin, Pictures: pictures, Image: image}
	return pruned, count, map[string]any{pruneRearmKey: c.pendingRearm, pruneCreditKey: contexts.Sized{}}
}
