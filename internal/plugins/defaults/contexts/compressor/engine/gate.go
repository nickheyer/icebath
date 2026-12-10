package engine

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/rs/zerolog/log"
)

// feasibilityMiddle is the minimum middle-to-threshold ratio required to run LLM summarization after an ineffective compaction.
const feasibilityMiddle = 0.10

// tripped reports whether two consecutive compactions failed to drop prompt tokens below threshold.
func (c *compressor) tripped() bool {
	return c.ineffective >= 2
}

// blockReason returns the active gate reason and remaining seconds, or empty string if unblocked.
func (c *compressor) blockReason(ignoreCooldown bool) string {
	until := c.cooldownUntil
	if ignoreCooldown {
		until = time.Time{}
	}
	for _, gate := range []struct {
		label string
		until time.Time
	}{{"cooldown", until}, {"structural_backoff", c.backoffUntil}} {
		if left := time.Until(gate.until); left > 0 {
			return fmt.Sprintf("%s:%.0f", gate.label, left.Seconds())
		}
	}
	if c.tripped() {
		return "ineffective"
	}
	return ""
}

// blockReasonQuiet returns blockReason without mutating recovery state for status inspection.
func (c *compressor) blockReasonQuiet() string {
	return c.blockReason(false)
}

// blocked checks whether automatic compression is gated, refreshing persisted guards from the store when locally blocked.
func (c *compressor) blocked(ctx context.Context, ignoreCooldown bool) string {
	ctx, cancel := context.WithTimeout(ctx, c.bounds().store)
	defer cancel()
	c.mu.Lock()
	held := c.blockedHere(ignoreCooldown)
	c.mu.Unlock()
	c.flush(ctx)
	if !held {
		return ""
	}
	c.refresh(ctx)
	c.mu.Lock()
	why := ""
	if c.blockedHere(ignoreCooldown) {
		why = cmp.Or(c.blockReason(ignoreCooldown), "blocked")
	}
	c.mu.Unlock()
	c.flush(ctx)
	return why
}

// blockedHere evaluates local cooldown, structural backoff, and ineffective-compaction recovery gates. Caller must hold c.mu.
func (c *compressor) blockedHere(ignoreCooldown bool) bool {
	for _, gate := range []struct {
		until time.Time
		skip  bool
		what  string
	}{{c.cooldownUntil, ignoreCooldown, "summary LLM in cooldown"}, {c.backoffUntil, false, "structural no-op backoff"}} {
		if left := time.Until(gate.until); left > 0 && !gate.skip {
			log.Debug().Msgf("Compression deferred: %s for %.0fs", gate.what, left.Seconds())
			return true
		}
	}
	if !c.tripped() {
		c.setRecovery(time.Time{})
		return false
	}
	now := time.Now()
	switch {
	case c.recoveryDeadline.IsZero() || c.recoveryDeadline.Sub(now) > recoveryWindow:
		c.setRecovery(now.Add(recoveryWindow))
	case !now.Before(c.recoveryDeadline):
		c.setRecovery(time.Time{})
		if c.ineffective >= 2 {
			c.setIneffective(1)
		}
		log.Info().Msgf("Anti-thrashing recovery: %.0fs elapsed since guard tripped; allowing one probe (ineffective=%d fallback=%d).",
			recoveryWindow.Seconds(), c.ineffective, c.fallbackStreak)
		return false
	}
	log.Warn().Msgf("Compression skipped: repeated attempts did not reduce context (ineffective=%d fallback=%d). "+
		"Will retry in %.0fs; run /new or /compress <topic>.",
		c.ineffective, c.fallbackStreak, max(0, time.Until(c.recoveryDeadline).Seconds()))
	return true
}

// structuralNoOp activates backoff after a compression produced no usable window change.
func (c *compressor) structuralNoOp(reason string, messages int) {
	c.backoffUntil, c.backoffLen = time.Now().Add(backoffWindow), messages
	c.savings = 0
	log.Warn().Msgf("Compression skipped (%s): retrying in %.0fs (structural no-op backoff)", reason, backoffWindow.Seconds())
}

// liftBackoff clears structural backoff once the transcript grows beyond the previous message count.
func (c *compressor) liftBackoff(messages int) {
	if !c.backoffUntil.IsZero() && messages > c.backoffLen {
		c.backoffUntil = time.Time{}
	}
}

// rejected increments the ineffective counter when a compaction is rejected for increasing transcript size.
func (c *compressor) rejected() {
	c.setIneffective(c.ineffective + 1)
	log.Warn().Msgf("Compaction rejected before commit (would grow transcript); ineffective_compression_count=%d", c.ineffective)
}

// completed updates verification and fallback streak state after a compaction commits.
func (c *compressor) completed(usedFallback, skipped bool) {
	c.backoffUntil = time.Time{}
	c.verify = true
	if skipped {
		log.Info().Msgf("Compaction completed via pre-LLM summary skip; fallback_compression_streak unchanged (%d)", c.fallbackStreak)
		return
	}
	if usedFallback {
		c.fallbackStreak++
		log.Warn().Msgf("Compaction completed with deterministic fallback summary; fallback_compression_streak=%d", c.fallbackStreak)
	} else {
		c.fallbackStreak = 0
	}
	c.persistFallback()
	c.resetOverload()
}

// benched reports whether LLM summarization is skipped due to consecutive fallback summaries, allowing one probe per recoveryWindow.
func (c *compressor) benched() bool {
	if c.fallbackStreak < 2 {
		c.setProbeAt(time.Time{})
		return false
	}
	now := time.Now()
	if !c.probeAt.IsZero() && !now.Before(c.probeAt) {
		c.setProbeAt(time.Time{})
		log.Info().Msgf("Compression: probing summary model again after %d consecutive fallback summaries", c.fallbackStreak)
		return false
	}
	if c.probeAt.IsZero() || c.probeAt.Sub(now) > recoveryWindow {
		c.setProbeAt(now.Add(recoveryWindow))
	}
	c.feasibilitySkip = true
	c.record.Failure = "summary_model_benched"
	log.Warn().Msgf("Compression: %d consecutive fallback summaries; skipping LLM summarization and using deterministic message "+
		"dropping (next probe in %.0fs).", c.fallbackStreak, max(0, time.Until(c.probeAt).Seconds()))
	return true
}

// tooSmall skips LLM summarization when the middle segment is tiny relative to threshold after a prior ineffective compaction.
func (c *compressor) tooSmall(middle, start, end int) bool {
	if c.ineffective < 1 || middle >= int(float64(c.threshold)*feasibilityMiddle) {
		return false
	}
	c.feasibilitySkip = true
	c.prellmSkips++
	log.Warn().Msgf("Compression: middle section (%d tokens at indices %d-%d) is below %.0f%% of threshold (%d tokens); skipping LLM "+
		"summarization and using deterministic message dropping (prellm_skip_count=%d).",
		middle, start, end, feasibilityMiddle*100, c.threshold, c.prellmSkips)
	return true
}
