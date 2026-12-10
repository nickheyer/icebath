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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Keys of the session's model settings the compressor keeps state under
const (
	// When the summarising model benched after repeated fallbacks is tried again, in seconds since the epoch
	probeKey = "_fallback_probe_at"
	// Size the transcript must grow back to before the next early trim of tool output, with the pictures it priced and their price
	pruneRearmKey = "_proactive_prune_rearm_tokens"
	// Tokens the trims on an expired cache freed since the last trim on a live one, which lower the reclaim that one needs, with the pictures
	// they freed and their price
	pruneCreditKey = "_proactive_prune_cold_credit"
)

const (
	// Wait after the guard against useless compressions trips, and after a compaction that changed nothing, before trying again
	recoveryWindow = 300 * time.Second
	backoffWindow  = 300 * time.Second
	// Wait after a summary failure that no other rung sets
	failureCooldown = 600 * time.Second
	// The store keeps a deadline as seconds in a float, so a deadline read back can fall short of the one written by this much at most
	storedSlack = time.Millisecond
)

// Rungs of the wait after a summary that timed out or was cut off, by failures in a row
var timeoutLadder = []time.Duration{60 * time.Second, 300 * time.Second, 900 * time.Second}

// Clears the guards load reads back from the store, each counted as changed here. Called with the lock held
func (c *compressor) forget() {
	c.cooldownUntil, c.persistFailed, c.lastError = time.Time{}, false, ""
	c.timeoutFailures, c.truncationFailures, c.fallbackStreak, c.overloadAborts = 0, 0, 0, 0
	c.ineffective, c.prellmSkips = 0, 0
	c.recoveryDeadline, c.backoffUntil, c.probeAt = time.Time{}, time.Time{}, time.Time{}
	c.pruneRearm, c.pendingRearm, c.reclaimed = contexts.Sized{}, contexts.Sized{}, ""
	c.touch(keptFallback, keptIneffective, keptOverload, keptRecovery, keptCooldown, keptProbe, keptRunway)
}

// Reads the session's stored guards: the failure cooldown, the streaks, the recovery deadline and the model settings the compressor keeps.
// A guard changed here while the store was read keeps the change. Called without the lock
func (c *compressor) load(ctx context.Context) {
	c.mu.Lock()
	c.forget()
	c.rebased++
	store, session, marks := c.store, c.session, c.changed
	c.mu.Unlock()
	if store == nil || session == "" {
		return
	}
	// The reads follow every write queued before them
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

// Whether a stored failure is one of the cleanup of the session's chat before a reply that holds off that cleanup alone, never the
// compressor of the reply itself
func hygieneOnly(text string) bool {
	return sessions.CleanupOnly(strings.TrimSpace(text))
}

// Value under the key of the session's model settings, nil when the key is not set or could not be read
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

// Writes one key of the model settings of the conversation at the newest session of its compression chain, so a continuation published
// meanwhile takes it, nil removing it. Called with the lock held
func (c *compressor) setModelConfig(key string, value any) {
	c.patchModelConfig(map[string]any{key: value})
}

// Writes the keys of the model settings of the conversation in one write, as setModelConfig writes one. Called with the lock held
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

// Tokens the trims on an expired cache freed since the last trim on a live one, as the session keeps them. The store holds the one
// figure, written with the messages of each trim, so a trim that was not stored never counts. Called without the lock
func (c *compressor) coldCredit(ctx context.Context, store sessions.Store, session string) contexts.Sized {
	if store == nil || session == "" {
		return contexts.Sized{}
	}
	ctx, cancel := context.WithTimeout(ctx, c.bounds().store)
	defer cancel()
	return contexts.SizedOf(configValue(ctx, store, session, pruneCreditKey))
}

// Removes the runway of the early trim and the credit of the trims on an expired cache from the session's model settings in one write,
// for a compaction or a model that starts the session's trims over. Called with the lock held
func (c *compressor) clearRunway() {
	c.touch(keptRunway)
	c.patchModelConfig(map[string]any{pruneRearmKey: nil, pruneCreditKey: nil})
}

// Stores the runway a trim on a live cache moved to, with the credit it spent, for a trim whose messages were stored without them. Called
// with the lock held
func (c *compressor) storeRunway(rearm contexts.Sized) {
	c.touch(keptRunway)
	c.patchModelConfig(map[string]any{pruneRearmKey: rearm, pruneCreditKey: contexts.Sized{}})
}

// The figures of the status the cache edge reads: the newest count as held, the size the last compaction left, the growth a session
// needs past it before it is compacted again, and whether a failed summary holds compressions off
func (c *compressor) edge(status *contexts.Status) {
	status.LastPrompt, status.Baseline = c.lastPrompt, c.roughAfter.At(c.imageTokens())
	status.Floor = int(float64(c.threshold) * c.s.targetRatio)
	status.Cooldown = time.Until(c.cooldownUntil) > 0
}

// Stores one counter of the session as this process holds it. Each counter is a write of its own, so a counter another process changed is
// left as it is. Called with the lock held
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

// Stores the recovery deadline of the session as this process holds it, the zero time disarming it. Called with the lock held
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

// Stores the streaks and the recovery deadline as they are now, for a session the compressor moved to or an attempt put back as it was.
// Called with the lock held
func (c *compressor) persist() {
	c.storeCounter(sessions.CounterFallback, c.fallbackStreak)
	c.storeCounter(sessions.CounterIneffective, c.ineffective)
	c.storeCounter(sessions.CounterOverload, c.overloadAborts)
	c.storeRecovery()
}

// Stores the count of summaries in a row that fell back. Called with the lock held
func (c *compressor) persistFallback() {
	c.touch(keptFallback)
	c.storeCounter(sessions.CounterFallback, c.fallbackStreak)
}

// Starts the count of summaries in a row that gave up on an overloaded provider again, and always stores it, since another process that
// runs the session may have counted on the stored one. Called with the lock held
func (c *compressor) resetOverload() {
	c.overloadAborts = 0
	c.touch(keptOverload)
	c.storeCounter(sessions.CounterOverload, 0)
}

// Stores the failure cooldown as this process holds it: a running one keeps the later of its deadline and the stored one, and one that ran
// out clears the stored one. persistFailed tells, once the write ran, whether the store failed to keep the running one. Called with the lock
// held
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
		// The store logs a write it could not make and returns nothing, so the cooldown is read back to tell whether it holds this one
		kept, _, err := store.ActiveCooldown(ctx, session, time.Now())
		failed := err != nil || kept.Add(storedSlack).Before(until)
		c.mu.Lock()
		if c.store == store && c.session == session && c.changed[keptCooldown] == mark {
			c.persistFailed = failed
		}
		c.mu.Unlock()
	})
}

// The write that clears the stored failure cooldown, unless the stored one is a wait the cleanup of the session's chat keeps for itself,
// which is none of the compressor's to clear
func clearStored(store sessions.Store, session string) func(ctx context.Context) {
	return func(ctx context.Context) {
		if until, failure, err := store.ActiveCooldown(ctx, session, time.Now()); err == nil && !until.IsZero() && hygieneOnly(failure) {
			return
		}
		store.ClearCooldown(ctx, session)
	}
}

// Sets the count of compactions that left the request over the trigger, stored when it changed. Called with the lock held
func (c *compressor) setIneffective(count int) {
	if count == c.ineffective {
		return
	}
	c.ineffective = count
	c.touch(keptIneffective)
	c.storeCounter(sessions.CounterIneffective, count)
}

// Sets when the guard against useless compressions lets one probe through, stored when it changed. Called with the lock held
func (c *compressor) setRecovery(deadline time.Time) {
	if deadline.Equal(c.recoveryDeadline) {
		return
	}
	c.recoveryDeadline = deadline
	c.touch(keptRecovery)
	c.storeRecovery()
}

// Sets when the benched summarising model is tried again, stored when it changed. Called with the lock held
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

// Holds summaries off for at least the time given after a failure, kept with the session. Called with the lock held
func (c *compressor) holdOff(wait time.Duration, failure string) {
	if until := time.Now().Add(wait); until.After(c.cooldownUntil) {
		c.cooldownUntil = until
	}
	c.lastError = failure
	c.touch(keptCooldown)
	c.persistCooldown()
}

// Holds summaries off as holdOff does, and returns once the store kept it. Called without the lock
func (c *compressor) recordCooldown(wait time.Duration, failure string) {
	c.mu.Lock()
	c.holdOff(wait, failure)
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

// Holds summaries off after one that timed out or stalled, on the ladder of waits and never shorter than the idle limit of the summary
// step. Called with the lock held
func (c *compressor) holdOffTimeout(failure string, idle time.Duration) {
	wait := max(nextRung(&c.timeoutFailures), idle)
	c.holdOff(wait, "The summary model took too long, so summaries pause for "+strs.About(wait)+": "+failure)
}

// Records a summary that timed out or stalled as holdOffTimeout does, and returns once the store kept it. Called without the lock
func (c *compressor) recordTimeout(failure, _ string, idle time.Duration) {
	c.mu.Lock()
	c.holdOffTimeout(failure, idle)
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

// Next rung of the ladder of waits, the counter moved on
func nextRung(counter *int) time.Duration {
	*counter++
	return timeoutLadder[min(*counter, len(timeoutLadder))-1]
}

// Clears the failure cooldown and its counters. Called with the lock held
func (c *compressor) liftCooldown() {
	c.cooldownUntil, c.lastError = time.Time{}, ""
	c.timeoutFailures, c.truncationFailures = 0, 0
	c.persistFailed = false
	c.touch(keptCooldown)
	if c.store != nil && c.session != "" {
		c.queue(clearStored(c.store, c.session))
	}
}

// Clears the failure cooldown as liftCooldown does, and returns once the store cleared it. Called without the lock
func (c *compressor) clearCooldown() {
	c.mu.Lock()
	c.liftCooldown()
	c.mu.Unlock()
	ctx, cancel := c.detached()
	defer cancel()
	c.flush(ctx)
}

// Cooldown of the session as it stands, read again from the store when asked: the time left and why; 0 when none. A cooldown changed here
// while the store was read keeps the change. Called without the lock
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

// Takes the stored failure cooldown, which holds summaries off until the time given, as the one this process holds, and returns the time
// left and why; 0 when none holds them off. A running cooldown this process could not store stays, since the store can't tell it was
// cleared. Called with the lock held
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

// Reads the failure cooldown and the counters of the session exactly as the store keeps them, expired or absent cooldowns included, and
// takes the cooldown as the one this process holds, so a compression given up before it was stored puts the stored state back as it was,
// with the store and the session they were read from. false for what could not be read. Called without the lock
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

// Puts the stored failure cooldown back as storedGuards read it. A cooldown that could not be read writes nothing, so a stored state
// nobody knew never turns into a write. Called with the lock held
func (c *compressor) restoreCooldown(snapshot sessions.CooldownSnapshot, known bool) {
	store, session := c.store, c.session
	if !known || store == nil || session == "" {
		return
	}
	c.queue(func(ctx context.Context) {
		if err := store.RestoreCooldown(ctx, session, snapshot); err != nil {
			log.Warn().Str("session", session).Err(err).Msg("The compression wait could not be put back after a summary was given up")
		}
	})
}

// Reads the stored guards again before a gate blocks, another process may have cleared or set them. A guard changed here while the store
// was read keeps the change. Called without the lock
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

// Counts a summary of the attempt of the generation that failed for the provider's overload. The stored count goes up by one in a single
// write and is the count from then on, so two processes that run the session never lose a strike. Without a stored session the count held
// here goes up alone. Called with the lock held, which it lets go while the store counts; false when the attempt lost the engine meanwhile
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
