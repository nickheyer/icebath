package authority

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// leaseScript answers each TryTurnLease from a script, where a bool is the answer and an error is returned, and answers false once the
// script runs out. It records the time, the TTL and the patience of each take. AcquireTurnLease calls no other verb of Coordination
type leaseScript struct {
	Coordination
	outcomes []any
	tries    []time.Time
	ttls     []time.Duration
	patience []time.Duration
}

func (s *leaseScript) TryTurnLease(_ context.Context, _, _ string, ttl, patience time.Duration) (bool, error) {
	s.tries = append(s.tries, time.Now())
	s.ttls = append(s.ttls, ttl)
	s.patience = append(s.patience, patience)
	if len(s.outcomes) == 0 {
		return false, nil
	}
	next := s.outcomes[0]
	s.outcomes = s.outcomes[1:]
	if err, ok := next.(error); ok {
		return false, err
	}
	return next.(bool), nil
}

// since returns the time from start to each take, in order
func (s *leaseScript) since(start time.Time) []time.Duration {
	out := make([]time.Duration, len(s.tries))
	for i, at := range s.tries {
		out[i] = at.Sub(start)
	}
	return out
}

// leaseBoard keeps one turn lease for each session in memory, with no expiry: a take wins when no one holds the session or holder holds
// it already, and a release by the holder frees it
type leaseBoard struct {
	Coordination
	held map[string]string
}

func (b *leaseBoard) TryTurnLease(_ context.Context, session, holder string, _, _ time.Duration) (bool, error) {
	if current, ok := b.held[session]; ok {
		return current == holder, nil
	}
	b.held[session] = holder
	return true, nil
}

func (b *leaseBoard) ReleaseTurnLease(_ context.Context, session, holder string) error {
	if b.held[session] == holder {
		delete(b.held, session)
	}
	return nil
}

// leaseWait returns DefaultLeaseWait with the longest wait, the poll and the notice time given
func leaseWait(wait, poll, every time.Duration) LeaseWait {
	out := DefaultLeaseWait()
	out.Wait, out.Poll, out.NoticeEvery = wait, poll, every
	return out
}

// TestLeaseValues pins the lifetimes and the usual wait of the turn lease and the compression lock.
func TestLeaseValues(t *testing.T) {
	if CompressionLockTTL != 300*time.Second || TurnLeaseTTL != 300*time.Second || TurnLeaseMinTTL != 100*time.Millisecond {
		t.Fatalf("lifetimes %v, %v, %v; want 300 s, 300 s and 0.1 s", CompressionLockTTL, TurnLeaseTTL, TurnLeaseMinTTL)
	}
	if TurnLeaseSweepGrace != 86400*time.Second {
		t.Fatalf("sweep grace %v, want a day", TurnLeaseSweepGrace)
	}
	if StorePatience >= 0 {
		t.Fatalf("StorePatience %v must stay apart from zero, which is one try", StorePatience)
	}
	want := LeaseWait{TTL: 300 * time.Second, Wait: 1800 * time.Second, Poll: time.Second, NoticeEvery: 15 * time.Second,
		Patience: 500 * time.Millisecond}
	got := DefaultLeaseWait()
	if got.TTL != want.TTL || got.Wait != want.Wait || got.Poll != want.Poll || got.NoticeEvery != want.NoticeEvery ||
		got.Patience != want.Patience || got.OnWait != nil || got.OnContended != nil {
		t.Fatalf("DefaultLeaseWait() = %+v, want %+v", got, want)
	}
}

// TestLeaseHolderForms checks that a holder names the process key the running registry made, whatever the work id holds, and that
// every holder in another form names no process, so it waits for its expiry.
func TestLeaseHolderForms(t *testing.T) {
	key := running.NewKey()
	for _, work := range []string{"turn-1", "turn:with:colons", ""} {
		holder := LeaseHolder(key, work)
		if holder != key+":"+work {
			t.Fatalf("LeaseHolder(%q, %q) = %q, want the key, a colon and the work id", key, work, holder)
		}
		if got, ok := HolderProcess(holder); !ok || got != key {
			t.Fatalf("HolderProcess(%q) = %q, %v; want %q", holder, got, ok, key)
		}
	}
	shaped := "12-l2x3k9-0a1b2c3d-0-0123456789abcdef"
	if got, ok := HolderProcess(shaped + ":turn"); !ok || got != shaped {
		t.Fatalf("HolderProcess of a key in the registry form = %q, %v; want %q", got, ok, shaped)
	}
	refused := []string{
		"",
		"unstructured",
		"pid=4242:turn=abc",
		":turn",
		key,
		"0-l2x3k9-0a1b2c3d-0-0123456789abcdef:turn",
		"-4-l2x3k9-0a1b2c3d-0-0123456789abcdef:turn",
		"x-l2x3k9-0a1b2c3d-0-0123456789abcdef:turn",
		"12-l2x3k9-0a1b2c3d-0-0123456789abcde:turn",
		"12-l2x3k9-0a1b2c3d-!-0123456789abcdef:turn",
		"12-l2x3k9-0a1b2c3d-0-01234567.9abcdef:turn",
		"12-l2x3k9-0a1b2c3d-0-01234567/9abcdef:turn",
		"12-l2x3k9-0a1b2c3d-0-0123456789abcdef-extra:turn",
		"12-" + strings.Repeat("a", 50) + "-0a1b2c3d-0-0123456789abcdef:turn",
	}
	for _, holder := range refused {
		if got, ok := HolderProcess(holder); ok {
			t.Errorf("HolderProcess(%q) = %q, true; want no process", holder, got)
		}
	}
}

// TestAcquireTurnLeaseFirstWin checks that a first take that wins returns at once, with no notice and no sleep.
func TestAcquireTurnLeaseFirstWin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{true}}
		var notices []time.Duration
		wait := leaseWait(10*time.Second, time.Second, 15*time.Second)
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won {
			t.Fatalf("AcquireTurnLease = %v, %v; want true", won, err)
		}
		if len(script.tries) != 1 || len(notices) != 0 || time.Since(start) != 0 {
			t.Fatalf("%d takes, notices %v, waited %v; want one take, no notice and no wait", len(script.tries), notices, time.Since(start))
		}
		if !slices.Equal(script.patience, []time.Duration{500 * time.Millisecond}) || script.ttls[0] != TurnLeaseTTL {
			t.Fatalf("patience %v, TTL %v; want 0.5 s and %v", script.patience, script.ttls[0], TurnLeaseTTL)
		}
	})
}

// TestAcquireTurnLeaseEndedContext checks that a wait whose context ended before the first take makes no take.
func TestAcquireTurnLeaseEndedContext(t *testing.T) {
	script := &leaseScript{outcomes: []any{true}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	won, err := AcquireTurnLease(ctx, script, "lease-root", "h", leaseWait(10*time.Second, time.Second, 15*time.Second))
	if err != nil || won || len(script.tries) != 0 {
		t.Fatalf("AcquireTurnLease = %v, %v after %d takes; want false, no error and no take", won, err, len(script.tries))
	}
}

// TestAcquireTurnLeaseEmptyArguments checks that a session or holder that no take can win returns at once without a take.
func TestAcquireTurnLeaseEmptyArguments(t *testing.T) {
	for _, pair := range [][2]string{{"", "h"}, {"lease-root", ""}} {
		script := &leaseScript{outcomes: []any{true}}
		won, err := AcquireTurnLease(t.Context(), script, pair[0], pair[1], DefaultLeaseWait())
		if err != nil || won || len(script.tries) != 0 {
			t.Fatalf("AcquireTurnLease(%q, %q) = %v, %v after %d takes; want false, no error and no take", pair[0], pair[1], won, err,
				len(script.tries))
		}
	}
}

// TestAcquireTurnLeasePollsAndNotices checks that misses take again every poll, notice at the first miss and then every notice time,
// and that the last sleep is cut to the end of the wait, which returns false.
func TestAcquireTurnLeasePollsAndNotices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{false, false, false, false, false, false, false, false, false, false}}
		var notices []time.Duration
		wait := leaseWait(2500*time.Millisecond, time.Second, 2*time.Second)
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || won {
			t.Fatalf("AcquireTurnLease = %v, %v; want false", won, err)
		}
		want := []time.Duration{0, time.Second, 2 * time.Second, 2500 * time.Millisecond}
		if got := script.since(start); !slices.Equal(got, want) {
			t.Fatalf("takes at %v, want %v: sleeps of 1 s, 1 s and 0.5 s", got, want)
		}
		if time.Since(start) != 2500*time.Millisecond {
			t.Fatalf("returned after %v, want 2.5 s", time.Since(start))
		}
		if want := []time.Duration{0, 2 * time.Second}; !slices.Equal(notices, want) {
			t.Fatalf("notices %v, want %v", notices, want)
		}
	})
}

// TestAcquireTurnLeaseNoticeEveryMiss checks that a notice time of zero notices after every miss.
func TestAcquireTurnLeaseNoticeEveryMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{false, false, true}}
		var notices []time.Duration
		wait := leaseWait(10*time.Second, 500*time.Millisecond, 0)
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won {
			t.Fatalf("AcquireTurnLease = %v, %v; want true", won, err)
		}
		if want := []time.Duration{0, 500 * time.Millisecond}; !slices.Equal(notices, want) || len(script.tries) != 3 {
			t.Fatalf("notices %v after %d takes, want %v after 3", notices, len(script.tries), want)
		}
	})
}

// TestAcquireTurnLeaseZeroWait checks that a wait of zero makes exactly one take and never sleeps.
func TestAcquireTurnLeaseZeroWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{false, true}}
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", leaseWait(0, time.Second, 15*time.Second))
		if err != nil || won || len(script.tries) != 1 || time.Since(start) != 0 {
			t.Fatalf("AcquireTurnLease = %v, %v after %d takes and %v; want false after one take and no wait", won, err,
				len(script.tries), time.Since(start))
		}
	})
}

// TestAcquireTurnLeaseContention checks that a take that waited past its patience for another writer is no holder: the contended
// callback runs and no notice does, the next take follows one short pause with the poll added to its patience, and every other store
// error, a transient one included, returns at once.
func TestAcquireTurnLeaseContention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{fault.Contention("The session database is busy with another writer.", nil), true}}
		contended := 0
		var notices []time.Duration
		wait := leaseWait(10*time.Second, 100*time.Millisecond, 15*time.Second)
		wait.OnContended = func() { contended++ }
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won {
			t.Fatalf("AcquireTurnLease = %v, %v; want true", won, err)
		}
		if len(script.tries) != 2 || contended != 1 || len(notices) != 0 {
			t.Fatalf("%d takes, %d contended, notices %v; want 2 takes, 1 contended and no notice", len(script.tries), contended, notices)
		}
		if want := []time.Duration{500 * time.Millisecond, 600 * time.Millisecond}; !slices.Equal(script.patience, want) {
			t.Fatalf("patience %v, want %v", script.patience, want)
		}
		if pause := script.tries[1].Sub(script.tries[0]); pause < 20*time.Millisecond || pause > 150*time.Millisecond {
			t.Fatalf("paused %v between the takes, want 20 ms to 150 ms", pause)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		for _, kind := range []*fault.Kind{fault.ErrPermanent, fault.ErrTransient} {
			script := &leaseScript{outcomes: []any{&fault.StoreError{Kind: kind, Text: "disk I/O error"}, true}}
			start := time.Now()
			won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", leaseWait(10*time.Second, 100*time.Millisecond, 0))
			if won || !errors.Is(err, kind) {
				t.Fatalf("AcquireTurnLease = %v, %v; want the store error of kind %v", won, err, kind)
			}
			if len(script.tries) != 1 || time.Since(start) != 0 {
				t.Fatalf("%d takes and %v; want one take and no wait", len(script.tries), time.Since(start))
			}
		}
	})
}

// TestAcquireTurnLeaseStorePatience checks that a wait asking for the usual patience of the store keeps asking for it after a contended
// take.
func TestAcquireTurnLeaseStorePatience(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{fault.Contention("The session database is busy with another writer.", nil), true}}
		wait := leaseWait(10*time.Second, 100*time.Millisecond, 15*time.Second)
		wait.Patience = StorePatience
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won || !slices.Equal(script.patience, []time.Duration{StorePatience, StorePatience}) {
			t.Fatalf("AcquireTurnLease = %v, %v with patience %v; want true with the usual patience twice", won, err, script.patience)
		}
	})
}

// TestAcquireTurnLeaseCallbackPanics checks that a panic in a callback is logged and the wait goes on.
func TestAcquireTurnLeaseCallbackPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		script := &leaseScript{outcomes: []any{false, fault.Contention("The session database is busy with another writer.", nil), true}}
		wait := leaseWait(10*time.Second, 100*time.Millisecond, 15*time.Second)
		wait.OnWait = func(time.Duration) { calls++; panic("notice failed") }
		wait.OnContended = func() { calls++; panic("contended notice failed") }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won {
			t.Fatalf("AcquireTurnLease = %v, %v; want true", won, err)
		}
		if calls != 2 || len(script.tries) != 3 || script.tries[1].Sub(start) != 100*time.Millisecond {
			t.Fatalf("%d callback calls and takes at %v; want both callbacks once and a second take after 0.1 s", calls,
				script.since(start))
		}
	})
}

// TestAcquireTurnLeaseEndsWithContext checks that a context that ends during a sleep ends the wait at that moment, with no error.
func TestAcquireTurnLeaseEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{}
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		start := time.Now()
		won, err := AcquireTurnLease(ctx, script, "lease-root", "h", leaseWait(10*time.Second, time.Second, 15*time.Second))
		if err != nil || won || time.Since(start) != 1500*time.Millisecond {
			t.Fatalf("AcquireTurnLease = %v, %v after %v; want false and no error after 1.5 s", won, err, time.Since(start))
		}
		if got, want := script.since(start), []time.Duration{0, time.Second}; !slices.Equal(got, want) {
			t.Fatalf("takes at %v, want %v", got, want)
		}
	})
}

// TestAcquireTurnLeaseWaitsForHolder checks the wait over leases a holder keeps: a wait of zero misses while another holder has the
// lease and wins once it released it, and a longer wait wins at the take after the release.
func TestAcquireTurnLeaseWaitsForHolder(t *testing.T) {
	board := &leaseBoard{held: map[string]string{}}
	if won, err := board.TryTurnLease(t.Context(), "lease-root", "holder-a", TurnLeaseTTL, StorePatience); err != nil || !won {
		t.Fatalf("the first take = %v, %v; want true", won, err)
	}
	if won, err := AcquireTurnLease(t.Context(), board, "lease-root", "holder-b", leaseWait(0, time.Second, 0)); err != nil || won {
		t.Fatalf("a wait of zero while holder-a has the lease = %v, %v; want false", won, err)
	}
	if err := board.ReleaseTurnLease(t.Context(), "lease-root", "holder-a"); err != nil {
		t.Fatal(err)
	}
	if won, err := AcquireTurnLease(t.Context(), board, "lease-root", "holder-b", leaseWait(0, time.Second, 0)); err != nil || !won {
		t.Fatalf("a wait of zero after the release = %v, %v; want true", won, err)
	}
	synctest.Test(t, func(t *testing.T) {
		board := &leaseBoard{held: map[string]string{"lease-root": "holder-a"}}
		wait := leaseWait(time.Minute, time.Second, 0)
		wait.OnWait = func(time.Duration) { board.ReleaseTurnLease(t.Context(), "lease-root", "holder-a") }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), board, "lease-root", "holder-b", wait)
		if err != nil || !won || time.Since(start) != time.Second || board.held["lease-root"] != "holder-b" {
			t.Fatalf("AcquireTurnLease = %v, %v after %v with holder %q; want holder-b after one poll", won, err, time.Since(start),
				board.held["lease-root"])
		}
	})
}
