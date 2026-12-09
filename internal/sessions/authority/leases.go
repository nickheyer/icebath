package authority

import (
	"context"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The lifetimes of the compression lock and the turn lease
const (
	// CompressionLockTTL is how long a compression lock lasts from its last take or refresh
	CompressionLockTTL = 5 * time.Minute
	// TurnLeaseTTL is how long a turn lease lasts from its last take or refresh
	TurnLeaseTTL = 5 * time.Minute
	// TurnLeaseMinTTL is the shortest turn lease: a take or refresh asking for less lasts this long
	TurnLeaseMinTTL = 100 * time.Millisecond
	// TurnLeaseSweepGrace is how long an expired turn lease stays before the next take deletes it, so a live holder whose refresh
	// stalled can still revive its lease, while the lease of a holder that stopped and that no one takes again does not stay for good
	TurnLeaseSweepGrace = 24 * time.Hour
)

// StorePatience asks a lease write for the usual write patience of the store. A patience of zero tries the write once without waiting
// for the store.
const StorePatience time.Duration = -1

// LeaseHolder returns the holder text for a lock or lease that the work with the id takes for the process with the key: the key, a
// colon and the id. A store judges the holder by the process the key names, so a lock or lease of a process that stopped is reclaimed
// before it expires.
func LeaseHolder(process, work string) string { return process + ":" + work }

// HolderProcess returns the process key that a lock or lease holder names, and false for a holder in another form: text without a
// colon, or text before the first colon that is not a key the running registry makes. Such a holder waits for its expiry, because no
// process can be asked about it.
func HolderProcess(holder string) (string, bool) {
	key, _, found := strings.Cut(holder, ":")
	if !found || !leaseKeyShaped(key) {
		return "", false
	}
	return key, true
}

// leaseKeyShaped reports whether key has the form of a key the running registry makes: five parts joined by dashes, the pid above
// zero, the time the key was made, eight random hex digits, the process start time in base 36 and the 16 characters of the place, at
// most 64 characters and no path character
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

// LeaseWait is how AcquireTurnLease waits for a turn lease that another holder has. TTL is the lifetime of each take. Wait is the
// longest wait: zero makes exactly one take. Poll is the time between two takes after a miss, at least ten milliseconds. NoticeEvery is
// the time between two calls of OnWait, and zero calls it after every miss. Patience is how long each take waits for the store, and
// StorePatience asks for its usual patience.
type LeaseWait struct {
	TTL         time.Duration
	Wait        time.Duration
	Poll        time.Duration
	NoticeEvery time.Duration
	Patience    time.Duration
	// OnWait is told how long the caller has waited since the first miss, at the first miss and then at most every NoticeEvery, so the
	// caller can say that the turn waits for another one. Nil tells nothing
	OnWait func(waited time.Duration)
	// OnContended is called when a take waited past its patience for another writer of the store, which is no holder. Nil calls nothing
	OnContended func()
}

// DefaultLeaseWait returns the usual wait for a turn lease: leases of TurnLeaseTTL, a wait of up to 30 minutes, a take every second, a
// notice every 15 seconds and takes that wait half a second for the store.
func DefaultLeaseWait() LeaseWait {
	return LeaseWait{TTL: TurnLeaseTTL, Wait: 30 * time.Minute, Poll: time.Second, NoticeEvery: 15 * time.Second,
		Patience: 500 * time.Millisecond}
}

// AcquireTurnLease waits for the turn lease on the conversation of the session without holding the store between takes, and reports
// whether holder took it. Each take is one TryTurnLease. A take that misses because another holder has the lease tells OnWait how long
// the wait lasts so far, at most every NoticeEvery, and sleeps Poll, the last sleep cut to the end of the wait. A take that waited past
// its patience for another writer of the store is no holder: OnContended is called, the next take may wait Patience plus Poll for that
// writer, never past the end of the wait, and it follows after one short random pause of 20 to 150 milliseconds, without a notice. Any
// other error of a take returns at once. Past the end of the wait it returns false. When ctx ends, before a take or during a sleep, it
// returns false with no error at once, and so does an empty session or holder, which no take can ever win. A panic in OnWait or
// OnContended is logged and the wait goes on.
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

// leaseJitter returns a random pause from 20 to 150 milliseconds, which spreads out the takes of waiters that met one writer
func leaseJitter() time.Duration {
	return 20*time.Millisecond + rand.N(130*time.Millisecond+1)
}

// leaseSleep waits d and reports true, or reports false at once when ctx ends first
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

// leaseNotify runs a callback of the wait and logs a panic in it, so a failing notice never ends the wait
func leaseNotify(what string, call func()) {
	defer func() {
		if failure := recover(); failure != nil {
			log.Debug().Str("callback", what).Interface("panic", failure).Msg("A turn lease wait callback failed, and the wait goes on")
		}
	}()
	call()
}
