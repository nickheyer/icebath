package authority

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Lock and lease TTL constants.
const (
	// CompressionLockTTL is the compression lock duration from the last acquire or refresh.
	CompressionLockTTL = 5 * time.Minute
	// TurnLeaseTTL is the turn lease duration from the last acquire or refresh.
	TurnLeaseTTL = 5 * time.Minute
	// TurnLeaseMinTTL is the minimum TTL enforced on turn lease acquires and refreshes.
	TurnLeaseMinTTL = 100 * time.Millisecond
	// TurnLeaseSweepGrace is how long an expired turn lease remains before the next acquire deletes it, allowing stalled holders
	// to refresh while eventually reaping abandoned leases.
	TurnLeaseSweepGrace = 24 * time.Hour
)

// StorePatience requests the store's default write patience; zero attempts one non-blocking write.
const StorePatience time.Duration = -1

// LeaseHolder formats a lock or lease holder identifier as "<process>:<work>".
// Stores verify the process prefix against the running registry so leases from stopped processes can be reclaimed early.
func LeaseHolder(process, work string) string { return process + ":" + work }

// HolderProcess extracts the process key from a formatted holder string, returning false if the prefix is not a registry key.
func HolderProcess(holder string) (string, bool) {
	key, _, found := strings.Cut(holder, ":")
	if !found || !leaseKeyShaped(key) {
		return "", false
	}
	return key, true
}

// leaseKeyShaped reports whether key matches the 5-segment running registry key format within 64 chars and no path characters.
func leaseKeyShaped(key string) bool {
	if key == "" || len(key) > 64 || strings.ContainsAny(key, `/\.`) {
		return false
	}
	parts := strings.Split(key, "-")
	if len(parts) != 5 || len(parts[4]) != 16 {
		return false
	}
	if pid, err := strconv.Atoi(parts[0]); err != nil || pid <= 0 {
		return false
	}
	start, err := strconv.ParseInt(parts[3], 36, 64)
	return err == nil && start >= 0
}

// LeaseWait configures how AcquireTurnLease polls for a contested turn lease.
type LeaseWait struct {
	TTL         time.Duration
	Wait        time.Duration
	Poll        time.Duration
	NoticeEvery time.Duration
	Patience    time.Duration
	// OnWait receives elapsed wait time on the first miss and at most once per NoticeEvery afterward.
	OnWait func(waited time.Duration)
	// OnContended is invoked when a lease attempt times out on store write contention rather than another holder.
	OnContended func()
}

// DefaultLeaseWait returns the standard turn lease polling configuration (5m TTL, 30m timeout, 1s poll, 15s notice, 500ms patience).
func DefaultLeaseWait() LeaseWait {
	return LeaseWait{TTL: TurnLeaseTTL, Wait: 30 * time.Minute, Poll: time.Second, NoticeEvery: 15 * time.Second,
		Patience: 500 * time.Millisecond}
}

// AcquireTurnLease polls TryTurnLease until holder acquires the lease, Wait elapses, ctx is canceled, or a non-contention error occurs.
// Contention errors trigger OnContended and jittered backoff (20-150ms); holder conflicts trigger OnWait and Poll-spaced retries.
func AcquireTurnLease(ctx context.Context, c Coordination, session, holder string, wait LeaseWait) (bool, error) {
	if session == "" || holder == "" {
		return false, nil
	}
	deadline := time.Now().Add(max(wait.Wait, 0))
	every := max(wait.NoticeEvery, 0)
	patience := wait.Patience
	var started, noticed time.Time
	for {
		if ctx.Err() != nil {
			return false, nil
		}
		won, err := c.TryTurnLease(ctx, session, holder, wait.TTL, patience)
		if err != nil {
			if ctx.Err() != nil {
				return false, nil
			}
			if !errors.Is(err, fault.ErrContention) {
				return false, err
			}
			if notify := wait.OnContended; notify != nil {
				leaseNotify("contended", notify)
			}
			if wait.Patience >= 0 {
				patience = min(wait.Patience+max(wait.Poll, 0), max(wait.Patience, time.Until(deadline)))
			}
			now := time.Now()
			if !now.Before(deadline) {
				return false, nil
			}
			if !leaseSleep(ctx, min(leaseJitter(), max(deadline.Sub(now), time.Millisecond))) {
				return false, nil
			}
			continue
		}
		if won {
			return true, nil
		}
		patience = wait.Patience
		now := time.Now()
		remaining := deadline.Sub(now)
		if remaining <= 0 {
			return false, nil
		}
		if started.IsZero() {
			started = now
		}
		if notify := wait.OnWait; notify != nil && (noticed.IsZero() || every == 0 || now.Sub(noticed) >= every) {
			waited := max(now.Sub(started), 0)
			leaseNotify("wait", func() { notify(waited) })
			noticed = now
		}
		if !leaseSleep(ctx, min(max(wait.Poll, 10*time.Millisecond), remaining)) {
			return false, nil
		}
	}
}

// leaseJitter returns a random 20-150ms backoff to stagger waiters after store contention.
func leaseJitter() time.Duration {
	return 20*time.Millisecond + rand.N(130*time.Millisecond+1)
}

// leaseSleep sleeps for d or returns false immediately if ctx is canceled.
func leaseSleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// leaseNotify invokes a wait callback and logs any panic without aborting the lease wait.
func leaseNotify(what string, call func()) {
	defer func() {
		if failure := recover(); failure != nil {
			log.Debug().Str("callback", what).Interface("panic", failure).Msg("Turn lease wait callback panicked; continuing wait")
		}
	}()
	call()
}
