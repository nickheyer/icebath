package engine

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Session model config keys persisted by the compressor.
const (
	// Unix timestamp (seconds) when a benched summary model will next be probed.
	probeKey = "_fallback_probe_at"
	// Estimated transcript size threshold required before the next warm prune runs.
	pruneRearmKey = "_proactive_prune_rearm_tokens"
	// Tokens freed by cold-cache prunes since the last warm prune, lowering the next warm prune's reclaim minimum.
	pruneCreditKey = "_proactive_prune_cold_credit"
)

const (
	// Cooldown/backoff durations for ineffective-compaction recovery and structural no-ops.
	recoveryWindow = 300 * time.Second
	backoffWindow  = 300 * time.Second
	// Default cooldown after summary failures without a specific escalation rung.
	failureCooldown = 600 * time.Second
	// Tolerance for float-second rounding when reading persisted cooldown deadlines back.
	storedSlack = time.Millisecond
)

// timeoutLadder defines escalating cooldown durations for consecutive timeouts or truncations.
var timeoutLadder = []time.Duration{60 * time.Second, 300 * time.Second, 900 * time.Second}

// forget resets in-memory guards loaded from the store and marks them dirty. Caller must hold c.mu.
func (c *compressor) forget() {
	c.cooldownUntil, c.persistFailed, c.lastError = time.Time{}, false, ""
	c.timeoutFailures, c.truncationFailures, c.fallbackStreak, c.overloadAborts = 0, 0, 0, 0
	c.ineffective, c.prellmSkips = 0, 0
	c.recoveryDeadline, c.backoffUntil, c.probeAt = time.Time{}, time.Time{}, time.Time{}
	c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
	c.touch(keptFallback, keptIneffective, keptOverload, keptRecovery, keptCooldown, keptProbe, keptRunway)
}

// load reads persisted guards, counters, and prune rearm state from the store, preserving newer local mutations.
func (c *compressor) load(ctx context.Context) {
	c.mu.Lock()
	c.forget()
	c.rebased++
	store, session, marks := c.store, c.session, c.changed
	c.mu.Unlock()
	if store == nil || session == "" {
		return
	}
	// Drain queued writes before reading persisted state.
	c.flush(ctx)
	counters, countersErr := store.Counters(ctx, session)
	until, failure, cooldownErr := store.ActiveCooldown(ctx, session, time.Now())
	probe := configValue(ctx, store, session, probeKey)
	rearm := configValue(ctx, store, session, pruneRearmKey)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store != store || c.session != session {
		return
	}
	held := func(key durable) bool { return c.changed[key] == marks[key] }
	if countersErr != nil {
		log.Debug().Str("session", session).Err(countersErr).Msg("compression counters lookup failed")
	} else {
		if held(keptFallback) {
			c.fallbackStreak = counters.Fallback
		}
		if held(keptIneffective) {
			c.ineffective = counters.Ineffective
		}
		if held(keptOverload) {
			c.overloadAborts = counters.Overload
		}
		if held(keptRecovery) {
			c.recoveryDeadline = counters.Recovery
		}
	}
	if cooldownErr != nil {
		log.Debug().Str("session", session).Err(cooldownErr).Msg("compression failure cooldown lookup failed")
	} else if held(keptCooldown) && !until.IsZero() && !hygieneOnly(failure) {
		c.cooldownUntil, c.lastError = until, failure
	}
	if at := cast.ToFloat64(probe); at > 0 && held(keptProbe) {
		c.probeAt = time.Unix(0, int64(at*1e9))
	}
	if held(keptRunway) {
		c.pruneRearm = contexts.SizedOf(rearm)
	}
}

// hygieneOnly reports whether failure belongs exclusively to pre-reply chat cleanup.
func hygieneOnly(text string) bool {
	return sessions.CleanupOnly(strings.TrimSpace(text))
}

// configValue reads and JSON-decodes a single model config key from the store.
func configValue(ctx context.Context, store sessions.Store, session, key string) any {
	raw, err := store.ConfigValue(ctx, session, key)
	if err != nil {
		log.Debug().Str("key", key).Err(err).Msg("compression model settings lookup failed")
		return nil
	}
	var value any
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return value
}

// setModelConfig queues a single-key model config update on the active session chain tip. Caller must hold c.mu.
func (c *compressor) setModelConfig(key string, value any) {
	c.patchModelConfig(map[string]any{key: value})
}

// patchModelConfig queues a multi-key model config patch on the active session chain tip. Caller must hold c.mu.
func (c *compressor) patchModelConfig(patch map[string]any) {
	store, session := c.store, c.session
	if store == nil || session == "" {
		return
	}
	c.queue(func(ctx context.Context) {
		if _, err := store.PatchAtTip(ctx, session, patch); err != nil {
			log.Debug().Strs("keys", slices.Sorted(maps.Keys(patch))).Err(err).Msg("compression model settings persist failed")
		}
	})
}

// coldCredit reads the accumulated cold-prune token credit from the store without holding c.mu.
func (c *compressor) coldCredit(ctx context.Context, store sessions.Store, session string) contexts.Sized {
	if store == nil || session == "" {
		return contexts.Sized{}
	}
	ctx, cancel := context.WithTimeout(ctx, c.bounds().store)
	defer cancel()
	return contexts.SizedOf(configValue(ctx, store, session, pruneCreditKey))
}

// clearRunway queues removal of pruneRearmKey and pruneCreditKey from session config. Caller must hold c.mu.
func (c *compressor) clearRunway() {
	c.touch(keptRunway)
	c.patchModelConfig(map[string]any{pruneRearmKey: nil, pruneCreditKey: nil})
}

// storeRunway queues persistence of rearm and resets cold credit when commit did not include config patches. Caller must hold c.mu.
func (c *compressor) storeRunway(rearm contexts.Sized) {
	c.touch(keptRunway)
	c.patchModelConfig(map[string]any{pruneRearmKey: rearm, pruneCreditKey: contexts.Sized{}})
}

// edge populates cache-edge status metrics (LastPrompt, Baseline, Floor, Cooldown).
func (c *compressor) edge(status *contexts.Status) {
	status.LastPrompt, status.Baseline = c.lastPrompt, c.roughAfter.At(c.imageTokens())
	status.Floor = int(float64(c.threshold) * c.s.targetRatio)
	status.Cooldown = time.Until(c.cooldownUntil) > 0
}

// storeCounter queues a single-counter persistence write. Caller must hold c.mu.
func (c *compressor) storeCounter(counter sessions.Counter, value int) {
	store, session := c.store, c.session
	if store == nil || session == "" {
		return
	}
	c.queue(func(ctx context.Context) {
		if err := store.SetCounter(ctx, session, counter, value); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("compression counter persist failed")
		}
	})
}

// storeRecovery queues persistence of the recovery deadline. Caller must hold c.mu.
func (c *compressor) storeRecovery() {
	store, session, deadline := c.store, c.session, c.recoveryDeadline
	if store == nil || session == "" {
		return
	}
	c.queue(func(ctx context.Context) {
		if err := store.SetRecovery(ctx, session, deadline); err != nil {
			log.Debug().Str("session", session).Err(err).Msg("compression recovery deadline persist failed")
		}
	})
}

// persist queues persistence writes for all streak counters and the recovery deadline. Caller must hold c.mu.
func (c *compressor) persist() {
	c.storeCounter(sessions.CounterFallback, c.fallbackStreak)
	c.storeCounter(sessions.CounterIneffective, c.ineffective)
	c.storeCounter(sessions.CounterOverload, c.overloadAborts)
	c.storeRecovery()
}

// persistFallback queues persistence of fallbackStreak. Caller must hold c.mu.
func (c *compressor) persistFallback() {
	c.touch(keptFallback)
	c.storeCounter(sessions.CounterFallback, c.fallbackStreak)
}

// resetOverload resets overloadAborts to 0 locally and in the store. Caller must hold c.mu.
func (c *compressor) resetOverload() {
	c.overloadAborts = 0
	c.touch(keptOverload)
	c.storeCounter(sessions.CounterOverload, 0)
}

// persistCooldown queues persistence or clearing of cooldownUntil, tracking write failures in persistFailed. Caller must hold c.mu.
func (c *compressor) persistCooldown() {
	c.persistFailed = false
	store, session := c.store, c.session
	if store == nil || session == "" {
		return
	}
	if time.Until(c.cooldownUntil) <= 0 {
		c.queue(clearStored(store, session))
		return
	}
	until, failure, mark := c.cooldownUntil, c.lastError, c.changed[keptCooldown]
	c.queue(func(ctx context.Context) {
		store.RecordCooldown(ctx, session, until, failure)
		// Verify persistence by reading back the active cooldown because RecordCooldown does not return an error.
		kept, _, err := store.ActiveCooldown(ctx, session, time.Now())
		failed := err != nil || kept.Add(storedSlack).Before(until)
		c.mu.Lock()
		if c.store == store && c.session == session && c.changed[keptCooldown] == mark {
			c.persistFailed = failed
		}
		c.mu.Unlock()
	})
}

// clearStored returns an effect that clears the stored cooldown unless it is owned by pre-reply chat cleanup.
func clearStored(store sessions.Store, session string) func(ctx context.Context) {
	return func(ctx context.Context) {
		if until, failure, err := store.ActiveCooldown(ctx, session, time.Now()); err == nil && !until.IsZero() && hygieneOnly(failure) {
			return
		}
		store.ClearCooldown(ctx, session)
	}
}

// setIneffective updates ineffective and persists it if changed. Caller must hold c.mu.
func (c *compressor) setIneffective(count int) {
	if count == c.ineffective {
		return
	}
	c.ineffective = count
	c.touch(keptIneffective)
	c.storeCounter(sessions.CounterIneffective, count)
}

// setRecovery updates recoveryDeadline and persists it if changed. Caller must hold c.mu.
func (c *compressor) setRecovery(deadline time.Time) {
	if deadline.Equal(c.recoveryDeadline) {
		return
	}
	c.recoveryDeadline = deadline
	c.touch(keptRecovery)
	c.storeRecovery()
}

// setProbeAt updates probeAt and persists it if changed. Caller must hold c.mu.
func (c *compressor) setProbeAt(at time.Time) {
	if at.Equal(c.probeAt) {
		return
	}
	c.probeAt = at
	c.touch(keptProbe)
	var stored any
	if !at.IsZero() {
		stored = float64(at.UnixNano()) / 1e9
	}
	c.setModelConfig(probeKey, stored)
}

// holdOff sets a cooldown of at least wait and persists it. Caller must hold c.mu.
func (c *compressor) holdOff(wait time.Duration, failure string) {
	if until := time.Now().Add(wait); until.After(c.cooldownUntil) {
		c.cooldownUntil = until
	}
	c.lastError = failure
	c.touch(keptCooldown)
	c.persistCooldown()
}

// recordCooldown sets and flushes a failure cooldown to the store without holding c.mu.
func (c *compressor) recordCooldown(wait time.Duration, failure string) {
	c.mu.Lock()
	c.holdOff(wait, failure)
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

// holdOffTimeout applies an escalating timeout cooldown floored at idle. Caller must hold c.mu.
func (c *compressor) holdOffTimeout(failure string, idle time.Duration) {
	wait := max(nextRung(&c.timeoutFailures), idle)
	c.holdOff(wait, "Summary model timed out; pausing summaries for "+strs.About(wait)+": "+failure)
}

// recordTimeout sets and flushes a timeout cooldown to the store without holding c.mu.
func (c *compressor) recordTimeout(failure, _ string, idle time.Duration) {
	c.mu.Lock()
	c.holdOffTimeout(failure, idle)
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

// nextRung increments counter and returns the corresponding timeoutLadder duration.
func nextRung(counter *int) time.Duration {
	*counter++
	return timeoutLadder[min(*counter, len(timeoutLadder))-1]
}

// liftCooldown clears the local and persisted failure cooldown and counters. Caller must hold c.mu.
func (c *compressor) liftCooldown() {
	c.cooldownUntil, c.lastError = time.Time{}, ""
	c.timeoutFailures, c.truncationFailures = 0, 0
	c.persistFailed = false
	c.touch(keptCooldown)
	if c.store != nil && c.session != "" {
		c.queue(clearStored(c.store, c.session))
	}
}

// clearCooldown clears and flushes the failure cooldown without holding c.mu.
func (c *compressor) clearCooldown() {
	c.mu.Lock()
	c.liftCooldown()
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

// cooldown returns the active cooldown duration and reason, optionally refreshing from the store. Caller must not hold c.mu.
func (c *compressor) cooldown(ctx context.Context, refresh bool) (time.Duration, string) {
	c.mu.Lock()
	local, why := time.Until(c.cooldownUntil), c.lastError
	store, session, mark := c.store, c.session, c.changed[keptCooldown]
	c.mu.Unlock()
	if local > 0 && !refresh || store == nil || session == "" {
		return max(local, 0), why
	}
	c.flush(ctx)
	until, failure, err := store.ActiveCooldown(ctx, session, time.Now())
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		log.Debug().Err(err).Msg("compression failure cooldown lookup failed")
		return max(time.Until(c.cooldownUntil), 0), c.lastError
	}
	if c.store != store || c.session != session || c.changed[keptCooldown] != mark {
		return max(time.Until(c.cooldownUntil), 0), c.lastError
	}
	return c.takeStored(until, failure)
}

// takeStored adopts a stored cooldown deadline unless it is expired, hygiene-owned, or superseded by an unpersisted local cooldown. Caller must hold c.mu.
func (c *compressor) takeStored(until time.Time, failure string) (time.Duration, string) {
	remaining := time.Until(until)
	if remaining <= 0 || hygieneOnly(failure) {
		if local := time.Until(c.cooldownUntil); local > 0 && c.persistFailed {
			return local, c.lastError
		}
		c.cooldownUntil, c.lastError = time.Time{}, ""
		return 0, ""
	}
	c.cooldownUntil, c.lastError, c.persistFailed = until, failure, false
	return remaining, failure
}

// storedGuards reads persisted cooldown snapshots and counters from the store for Snapshot rollback. Caller must not hold c.mu.
func (c *compressor) storedGuards(ctx context.Context) (sessions.CooldownSnapshot, bool, sessions.Counters, bool, sessions.Store, string) {
	c.mu.Lock()
	store, session, mark := c.store, c.session, c.changed[keptCooldown]
	c.mu.Unlock()
	if store == nil || session == "" {
		return sessions.CooldownSnapshot{}, false, sessions.Counters{}, false, store, session
	}
	c.flush(ctx)
	counters, err := store.Counters(ctx, session)
	counted := err == nil
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("compression counters lookup failed")
	}
	snapshot, err := store.CooldownSnapshot(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("compression failure cooldown snapshot failed")
		return sessions.CooldownSnapshot{}, false, counters, counted, store, session
	}
	c.mu.Lock()
	if c.store == store && c.session == session && c.changed[keptCooldown] == mark {
		c.takeStored(snapshot.Until, snapshot.Error)
	}
	c.mu.Unlock()
	return snapshot, true, counters, counted, store, session
}

// restoreCooldown queues restoration of snapshot if it was successfully read. Caller must hold c.mu.
func (c *compressor) restoreCooldown(snapshot sessions.CooldownSnapshot, known bool) {
	store, session := c.store, c.session
	if !known || store == nil || session == "" {
		return
	}
	c.queue(func(ctx context.Context) {
		if err := store.RestoreCooldown(ctx, session, snapshot); err != nil {
			log.Warn().Str("session", session).Err(err).Msg("Failed to restore compression cooldown after cancelled summary")
		}
	})
}

// refresh reloads cooldown and streak counters from the store, preserving newer local changes. Caller must not hold c.mu.
func (c *compressor) refresh(ctx context.Context) {
	c.cooldown(ctx, true)
	c.mu.Lock()
	store, session, marks := c.store, c.session, c.changed
	c.mu.Unlock()
	if store == nil || session == "" {
		return
	}
	counters, err := store.Counters(ctx, session)
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("compression counters lookup failed")
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store != store || c.session != session {
		return
	}
	if c.changed[keptIneffective] == marks[keptIneffective] {
		c.ineffective = counters.Ineffective
	}
	if c.changed[keptFallback] == marks[keptFallback] {
		c.fallbackStreak = counters.Fallback
	}
}

// countOverload increments the persisted overload counter across processes, falling back to local state if store is unavailable.
// Releases c.mu during the store call and returns false if the attempt lost engine ownership.
func (c *compressor) countOverload(ctx context.Context, gen uint64) bool {
	store, session := c.store, c.session
	if store == nil || session == "" {
		c.overloadAborts++
		c.touch(keptOverload)
		return true
	}
	mark := c.changed[keptOverload]
	c.mu.Unlock()
	bounded, cancel := context.WithTimeout(ctx, c.bounds().store)
	c.flush(bounded)
	count, found, err := store.Overloaded(bounded, session)
	cancel()
	c.mu.Lock()
	if !c.owns(ctx, gen) {
		return false
	}
	if err != nil {
		log.Debug().Str("session", session).Err(err).Msg("compression overload count failed")
	}
	if err == nil && found && count > 0 {
		if c.changed[keptOverload] == mark {
			c.overloadAborts = count
		}
		return true
	}
	c.overloadAborts++
	c.touch(keptOverload)
	return true
}
