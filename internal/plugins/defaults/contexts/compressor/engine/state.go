package engine

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Keys of the session's model settings the compressor keeps state under
const (
	// When the summarising model benched after repeated fallbacks is tried again, in seconds since the epoch
	probeKey = "_fallback_probe_at"
	// Size the transcript must grow back to before the next early trim of tool output
	pruneRearmKey = "_proactive_prune_rearm_tokens"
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

// Reads the session's stored guards: the failure cooldown, the streaks, the recovery deadline and the model settings the compressor keeps
func (c *compressor) load(ctx context.Context) {
	c.cooldownUntil, c.persistFailed, c.lastError = time.Time{}, false, ""
	c.timeoutFailures, c.truncationFailures, c.fallbackStreak, c.overloadAborts = 0, 0, 0, 0
	c.ineffective, c.prellmSkips = 0, 0
	c.recoveryDeadline, c.backoffUntil, c.probeAt = time.Time{}, time.Time{}, time.Time{}
	c.pruneRearm, c.pendingRearm, c.reclaimed = 0, 0, ""
	if c.store == nil || c.session == "" {
		return
	}
	if counters, err := c.store.Counters(ctx, c.session); err != nil {
		log.Debug().Str("session", c.session).Err(err).Msg("compression counters lookup failed")
	} else {
		c.fallbackStreak, c.ineffective, c.overloadAborts = counters.Fallback, counters.Ineffective, counters.Overload
		c.recoveryDeadline = counters.Recovery
	}
	if until, failure, err := c.store.ActiveCooldown(ctx, c.session, time.Now()); err != nil {
		log.Debug().Str("session", c.session).Err(err).Msg("compression failure cooldown lookup failed")
	} else if !until.IsZero() && !hygieneOnly(failure) {
		c.cooldownUntil, c.lastError = until, failure
	}
	if at := cast.ToFloat64(c.configValue(ctx, probeKey)); at > 0 {
		c.probeAt = time.Unix(0, int64(at*1e9))
	}
	c.pruneRearm = max(cast.ToInt(c.configValue(ctx, pruneRearmKey)), 0)
}

// Whether a stored failure is one of the cleanup of the session's chat before a reply that holds off that cleanup alone, never the
// compressor of the reply itself
func hygieneOnly(text string) bool {
	return sessions.CleanupOnly(strings.TrimSpace(text))
}

// Value under the key of the session's model settings, nil when the key is not set or could not be read
func (c *compressor) configValue(ctx context.Context, key string) any {
	raw, err := c.store.ConfigValue(ctx, c.session, key)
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
// meanwhile takes it, nil removing it. false when it could not be stored
func (c *compressor) setModelConfig(ctx context.Context, key string, value any) bool {
	if c.store == nil || c.session == "" {
		return false
	}
	if _, err := c.store.PatchAtTip(ctx, c.session, map[string]any{key: value}); err != nil {
		log.Debug().Str("key", key).Err(err).Msg("compression model settings persist failed")
		return false
	}
	return true
}

// Stores one counter of the session as this process holds it. Each counter is a write of its own, so a counter another process changed is
// left as it is
func (c *compressor) storeCounter(ctx context.Context, counter sessions.Counter, value int) {
	if c.store == nil || c.session == "" {
		return
	}
	if err := c.store.SetCounter(ctx, c.session, counter, value); err != nil {
		log.Debug().Str("session", c.session).Err(err).Msg("compression counter persist failed")
	}
}

// Stores the recovery deadline of the session as this process holds it, the zero time disarming it
func (c *compressor) storeRecovery(ctx context.Context) {
	if c.store == nil || c.session == "" {
		return
	}
	if err := c.store.SetRecovery(ctx, c.session, c.recoveryDeadline); err != nil {
		log.Debug().Str("session", c.session).Err(err).Msg("compression recovery deadline persist failed")
	}
}

// Stores the streaks and the recovery deadline as they are now, for a session the compressor moved to or an attempt put back as it was
func (c *compressor) persist(ctx context.Context) {
	c.storeCounter(ctx, sessions.CounterFallback, c.fallbackStreak)
	c.storeCounter(ctx, sessions.CounterIneffective, c.ineffective)
	c.storeCounter(ctx, sessions.CounterOverload, c.overloadAborts)
	c.storeRecovery(ctx)
}

// Stores the count of summaries in a row that fell back
func (c *compressor) persistFallback(ctx context.Context) {
	c.storeCounter(ctx, sessions.CounterFallback, c.fallbackStreak)
}

// Starts the count of summaries in a row that gave up on an overloaded provider again, and always stores it, since another process that
// runs the session may have counted on the stored one
func (c *compressor) resetOverload(ctx context.Context) {
	c.overloadAborts = 0
	c.storeCounter(ctx, sessions.CounterOverload, 0)
}

// Stores the failure cooldown as this process holds it: a running one keeps the later of its deadline and the stored one, and one that ran
// out clears the stored one. persistFailed tells afterwards whether the store failed to keep the running one
func (c *compressor) persistCooldown(ctx context.Context) {
	c.persistFailed = false
	if c.store == nil || c.session == "" {
		return
	}
	if time.Until(c.cooldownUntil) <= 0 {
		c.clearStored(ctx)
		return
	}
	c.store.RecordCooldown(ctx, c.session, c.cooldownUntil, c.lastError)
	// The store logs a write it could not make and returns nothing, so the cooldown is read back to tell whether it holds this one
	until, _, err := c.store.ActiveCooldown(ctx, c.session, time.Now())
	c.persistFailed = err != nil || until.Add(storedSlack).Before(c.cooldownUntil)
}

// Clears the stored failure cooldown, unless the stored one is a wait the cleanup of the session's chat keeps for itself, which is none of
// the compressor's to clear
func (c *compressor) clearStored(ctx context.Context) {
	if until, failure, err := c.store.ActiveCooldown(ctx, c.session, time.Now()); err == nil && !until.IsZero() && hygieneOnly(failure) {
		return
	}
	c.store.ClearCooldown(ctx, c.session)
}

// Sets the count of compactions that left the request over the trigger, stored when it changed
func (c *compressor) setIneffective(count int) {
	if count == c.ineffective {
		return
	}
	c.ineffective = count
	c.storeCounter(context.Background(), sessions.CounterIneffective, count)
}

// Sets when the guard against useless compressions lets one probe through, stored when it changed
func (c *compressor) setRecovery(deadline time.Time) {
	if deadline.Equal(c.recoveryDeadline) {
		return
	}
	c.recoveryDeadline = deadline
	c.storeRecovery(context.Background())
}

// Sets when the benched summarising model is tried again, stored when it changed
func (c *compressor) setProbeAt(ctx context.Context, at time.Time) {
	if at.Equal(c.probeAt) {
		return
	}
	c.probeAt = at
	var stored any
	if !at.IsZero() {
		stored = float64(at.UnixNano()) / 1e9
	}
	c.setModelConfig(ctx, probeKey, stored)
}

// Holds summaries off for at least the time given after a failure, kept with the session
func (c *compressor) recordCooldown(wait time.Duration, failure string) {
	if until := time.Now().Add(wait); until.After(c.cooldownUntil) {
		c.cooldownUntil = until
	}
	c.lastError = failure
	c.persistCooldown(context.Background())
}

// Records a summary that timed out or stalled on the ladder of waits, never shorter than the idle limit of the summary step
func (c *compressor) recordTimeout(failure, kind string, idle time.Duration) {
	wait := max(nextRung(&c.timeoutFailures), idle)
	c.recordCooldown(wait, "The summary model took too long, so summaries pause for "+strs.About(wait)+": "+failure)
}

// Next rung of the ladder of waits, the counter moved on
func nextRung(counter *int) time.Duration {
	*counter++
	return timeoutLadder[min(*counter, len(timeoutLadder))-1]
}

// Clears the failure cooldown and its counters
func (c *compressor) clearCooldown() {
	c.cooldownUntil, c.lastError = time.Time{}, ""
	c.timeoutFailures, c.truncationFailures = 0, 0
	c.persistFailed = false
	if c.store != nil && c.session != "" {
		c.clearStored(context.Background())
	}
}

// Cooldown of the session as it stands, read again from the store when asked: the time left and why; 0 when none
func (c *compressor) cooldown(ctx context.Context, refresh bool) (time.Duration, string) {
	local := time.Until(c.cooldownUntil)
	if local > 0 && !refresh {
		return local, c.lastError
	}
	if c.store == nil || c.session == "" {
		return max(local, 0), c.lastError
	}
	until, failure, err := c.store.ActiveCooldown(ctx, c.session, time.Now())
	if err != nil {
		log.Debug().Err(err).Msg("compression failure cooldown lookup failed")
		return max(local, 0), c.lastError
	}
	return c.takeStored(until, failure)
}

// Takes the stored failure cooldown, which holds summaries off until the time given, as the one this process holds, and returns the time
// left and why; 0 when none holds them off. A running cooldown this process could not store stays, since the store can't tell it was
// cleared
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

// Reads the failure cooldown of the session exactly as the store keeps it, expired or absent ones included, and takes it as the one this
// process holds, so a compression given up before it was stored puts the stored one back as it was. false when it could not be read
func (c *compressor) storedCooldown(ctx context.Context) (sessions.CooldownSnapshot, bool) {
	if c.store == nil || c.session == "" {
		return sessions.CooldownSnapshot{}, false
	}
	snapshot, err := c.store.CooldownSnapshot(ctx, c.session)
	if err != nil {
		log.Debug().Str("session", c.session).Err(err).Msg("compression failure cooldown snapshot failed")
		return sessions.CooldownSnapshot{}, false
	}
	c.takeStored(snapshot.Until, snapshot.Error)
	return snapshot, true
}

// Puts the stored failure cooldown back as storedCooldown read it, and checks that it reads so. A cooldown that could not be read writes
// nothing, so a stored state nobody knew never turns into a write
func (c *compressor) restoreCooldown(ctx context.Context, snapshot sessions.CooldownSnapshot, known bool) {
	if !known || c.store == nil || c.session == "" {
		return
	}
	if err := c.store.RestoreCooldown(ctx, c.session, snapshot); err != nil {
		log.Warn().Str("session", c.session).Err(err).Msg("The compression wait could not be put back after a summary was given up")
	}
}

// Reads the stored guards again before a gate blocks, another process may have cleared or set them
func (c *compressor) refresh(ctx context.Context) {
	c.cooldown(ctx, true)
	if c.store == nil || c.session == "" {
		return
	}
	counters, err := c.store.Counters(ctx, c.session)
	if err != nil {
		log.Debug().Str("session", c.session).Err(err).Msg("compression counters lookup failed")
		return
	}
	c.ineffective, c.fallbackStreak = counters.Ineffective, counters.Fallback
}

// Counts a summary that failed for the provider's overload. The stored count goes up by one in a single write and is the count from then
// on, so two processes that run the session never lose a strike. Without a stored session the count held here goes up alone
func (c *compressor) countOverload(ctx context.Context) {
	if c.store != nil && c.session != "" {
		count, found, err := c.store.Overloaded(ctx, c.session)
		if err != nil {
			log.Debug().Str("session", c.session).Err(err).Msg("compression overload count failed")
		}
		if err == nil && found && count > 0 {
			c.overloadAborts = count
			return
		}
	}
	c.overloadAborts++
}
