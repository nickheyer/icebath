package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Checks once per model that the summarising model takes what the trigger lets through: the trigger is lowered to its window, and one
// below the smallest window icebath runs on is refused. The lock is let go while the route and the window are asked for, and a caller that
// finds a check running waits for it. Called without the lock
func (c *compressor) feasibility(ctx context.Context, env *contexts.Env) error {
	c.mu.Lock()
	for c.probing != nil {
		running, started := c.probing, c.prober
		c.mu.Unlock()
		select {
		case <-running:
		case <-started:
			// A check whose caller was stopped, such as a try the watchdog gave up, may never return, so it is left to end without effect
			// and the check runs again here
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
	// A route the engine was bound to since, or a caller that took the check over, starts a check of its own
	if c.probe != probe {
		return nil
	}
	// A check the caller stopped is no verdict on the summarising model, which the next check judges
	if ctx.Err() != nil {
		c.feasible = false
		return ctx.Err()
	}
	if err != nil {
		configured := strings.TrimSpace(env.Config.GetString("auxiliary." + Task + ".provider"))
		message := "⚠ No helper model can summarize long sessions, so their older messages are cut without a summary. Connect a provider " +
			"with /providers, or set a summary model in /settings under Helper models › Summaries."
		if unavailable, ok := errors.AsType[*auxiliary.Unavailable](err); ok {
			// The provider set for summaries can't take a call now, and its own reason says what to do
			message = "⚠ Older messages of long sessions are cut without a summary while the summary provider can't take calls. " +
				unavailable.Error()
		} else if configured != "" && configured != "auto" {
			// The provider is named as the settings write it, never with the value of a variable it names
			named := strings.TrimSpace(cast.ToString(env.Config.Written("auxiliary." + Task + ".provider")))
			message = fmt.Sprintf("⚠ The summary provider %s can't be used, so older messages of long sessions are cut without a summary. Sign "+
				"in to %s again, or pick another provider in /settings under Helper models › Summaries.", named, named)
		}
		c.say(message)
		log.Warn().Msg("No auxiliary LLM provider for compression — summaries will be unavailable.")
		return nil
	}
	if window <= 0 {
		c.feasible = false
		return nil
	}
	if window < minimumWindow {
		c.feasible = false
		return fmt.Errorf("The summary model %s reads at most %s tokens, fewer than the %s that summaries need. Pick a model that reads at "+
			"least %s tokens in /settings under Helper models › Summaries, or set Context window there if icebath has its size wrong.", route.Model,
			strs.Thousands(window), strs.Thousands(minimumWindow), strs.Thousands(minimumWindow))
	}
	if window < c.threshold {
		c.lower(route.Model, route.Provider, route.BaseURL, window)
	}
	return nil
}

// Lowers the trigger to the summarising model's window and tells the user how to make it last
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
	message := fmt.Sprintf("⚠ The summary model %s on %s reads at most %s tokens, but %s was summarized at %s, so this session is now summarized "+
		"at %s tokens.", model, label, strs.Thousands(window), main, strs.Thousands(old), strs.Thousands(window))
	if c.window == 0 || recomputed <= window {
		message += fmt.Sprintf("\nTo keep it that way, pick a summary model that reads at least %s tokens in /settings under Helper models › "+
			"Summaries, or set Start at to %d%% in /settings under Long sessions › Summaries.", strs.Thousands(old), safe)
	} else {
		message += fmt.Sprintf("\nTo keep it that way, pick a summary model that reads at least %s tokens in /settings under Helper models › "+
			"Summaries. Lowering Start at won't help, because with the %s-token window of %s icebath would still summarize at %s tokens, more "+
			"than the summary model's %s.", strs.Thousands(old), strs.Thousands(c.window), main, strs.Thousands(recomputed), strs.Thousands(window))
	}
	c.say(message)
	log.Warn().Msgf("Auxiliary compression model %s has %d token context, below the main model's compression threshold of %d tokens — "+
		"auto-lowered session threshold to %d to keep compression working.", model, window, old, window)
}

// Whether the provider's count of the request puts it at or over the trigger
func (c *compressor) over(tokens int) bool {
	return c.threshold > 0 && tokens >= c.threshold
}

// Warns once for each reason and runway that a session over the trigger declined every way to shrink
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
	log.Warn().Msgf("Context is over the compression threshold (~%s of %s tokens) but reclamation did not run: %s (message-token estimate "+
		"%s, prune rearm mark %s). The session may keep growing until the provider rejects the request — /compact to compress history now.",
		strs.Thousands(tokens), strs.Thousands(c.threshold), reason, estimate, strs.Thousands(rearm))
}

// Least a trim on an expired cache must free: it breaks no cache, so it has no rewrite to make worth its while
const coldPruneReclaim = 16_000

// Rough size of the messages, as the trim weighs what it frees, each picture at the image price
func (c *compressor) weigh(messages []*sessionsv1.Message, image int) int {
	price, total := c.pricerAt(messages, image), 0
	for i := range messages {
		total += price(i)
	}
	return total
}

// Old tool results cut to summaries without a summary call: on a live cache once the session passes the early trim size, kept from doing it
// again until the transcript grows back by what it freed; on an expired cache whenever it frees enough, as there is no cache to break.
// The running turn the prune is told of is kept whole, and every result cut down has its original archived first, the line pointing at it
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
	// The runway, its credit and every weight of the trim price a picture alike, at what an image costs as the trim starts
	image := c.imageTokens()
	before := c.weigh(messages, image)
	// Under the runway the trim waits silently, unless the provider's count already puts the request over the trigger
	if !how.Cold && before < c.pruneRearm.At(image) && !c.over(tokens) {
		return messages, 0, nil
	}
	// The originals of what the trim cuts down are archived in the profile's folder and the trim is stored with the session, so a session
	// with neither is never trimmed
	if c.store == nil {
		return messages, 0, nil
	}
	if c.session == "" || env == nil || env.Config == nil {
		c.warnNoReclaim("prune:store_cannot_persist", tokens, 0)
		return messages, 0, nil
	}
	// The protected tail never starts inside the results of one reply: a boundary on a result moves back to the reply that called it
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
	// A trim on a live cache breaks the cached prompt, so it must free the least reclaim, less what trims on an expired cache freed since
	// the last one, and never less than a trim on an expired cache. That one needs the smaller of the least reclaim and its own floor when
	// the trim on a live cache is on, and its own floor otherwise
	gate, minimum := c.s.pruneMinReclaim, coldPruneReclaim
	if c.s.pruneTokens > 0 {
		minimum = min(gate, coldPruneReclaim)
	}
	// Whether a trim that frees that much needs the credit to clear its gate. The credit decides only between the floor and the least
	// reclaim, so the store is read for it only then, once, and always for a trim on an expired cache, which adds to it
	needs := func(freed int) bool { return !(how.Cold || freed < minimum || freed >= gate) }
	clears := func(freed int, credit contexts.Sized) bool {
		if !needs(freed) {
			return freed >= minimum
		}
		return freed >= max(minimum, gate-credit.At(image))
	}
	store, session := c.store, c.session
	// A compaction stored while the lock was let go rewrote the messages this trim read, so the trim is left for the next turn
	compressions, rebased := c.compressions, c.rebased
	freed := before - c.weigh(pruned, image)
	// The store is read and the originals are written without the lock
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
	// Each original is written to disk before its line stands in the messages, and a result whose original could not be written is kept
	// whole, so the reclaim is weighed again on what is left
	pruned, written, whole := tools.ArchivePruned(env.Config, session, messages, pruned)
	pruned = withPrunedSkillSafety(messages, pruned)
	count -= whole
	c.mu.Lock()
	after := c.weigh(pruned, image)
	c.mu.Unlock()
	reclaimed := max(0, before-after)
	// Pictures the trim took out of tool results, part of what it freed
	gone := max(0, contexts.Pictures(messages)-contexts.Pictures(pruned))
	if !read && (how.Cold || needs(reclaimed)) {
		credit = c.coldCredit(ctx, store, session)
	}
	c.mu.Lock()
	locked = true
	// A compaction stored meanwhile, or another session bound, leaves the trim for the next turn
	moved := c.compressions != compressions || c.rebased != rebased || c.store != store || c.session != session
	if moved || count <= 0 || !clears(reclaimed, credit) {
		if !moved {
			reason := "prune:reclaim_below_minimum"
			if whole > 0 {
				reason = "prune:archive_write_failed"
			}
			c.warnNoReclaim(reason, tokens, before)
		}
		// The originals written for a trim that is not made are removed without the lock
		c.mu.Unlock()
		locked = false
		tools.DiscardArchives(written)
		return messages, 0, nil
	}
	// A trim on an expired cache keeps the runway where it is and credits what it freed to the next trim on a live one, which needs a whole
	// runway of growth before the next rewrite and spends the credit. The runway moves once the messages are stored (Pruned), in the write
	// that stores them, so a trim that was not stored is tried again while the session stays over the trim size
	if how.Cold {
		c.pendingRearm = contexts.Sized{}
		credit = credit.Plus(contexts.Sized{Tokens: reclaimed, Pictures: gone, Image: image}, image)
		return pruned, count, map[string]any{pruneRearmKey: c.pruneRearm, pruneCreditKey: credit}
	}
	// The growth the runway waits for is what the trim freed, pictures and all, where that is more than the trim size and the least reclaim
	margin, pictures := max(reclaimed, c.s.pruneTokens, gate), contexts.Pictures(pruned)
	if margin == reclaimed {
		pictures += gone
	}
	c.pendingRearm = contexts.Sized{Tokens: after + margin, Pictures: pictures, Image: image}
	return pruned, count, map[string]any{pruneRearmKey: c.pendingRearm, pruneCreditKey: contexts.Sized{}}
}
