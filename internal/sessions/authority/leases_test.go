package authority

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// leaseScript replays scripted TryTurnLease outcomes and records attempt timestamps, TTLs, and patience values.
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

// since returns elapsed durations from start for each attempt.
func (s *leaseScript) since(start time.Time) []time.Duration {
	out := make([]time.Duration, len(s.tries))
	for i, at := range s.tries {
		out[i] = at.Sub(start)
	}
	return out
}

// leaseBoard tracks active turn leases in memory for contention/release tests.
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

// leaseWait returns DefaultLeaseWait with overridden wait, poll, and notice intervals.
func leaseWait(wait, poll, every time.Duration) LeaseWait {
	out := DefaultLeaseWait()
	out.Wait, out.Poll, out.NoticeEvery = wait, poll, every
	return out
}

// TestLeaseValues pins lease TTLs, sweep grace, StorePatience, and DefaultLeaseWait.
func TestLeaseValues(t *testing.T) {
	if CompressionLockTTL != 300*time.Second || TurnLeaseTTL != 300*time.Second || TurnLeaseMinTTL != 100*time.Millisecond {
		t.Fatalf("TTLs=%v,%v,%v; want 300s,300s,0.1s", CompressionLockTTL, TurnLeaseTTL, TurnLeaseMinTTL)
	}
	if TurnLeaseSweepGrace != 86400*time.Second {
		t.Fatalf("TurnLeaseSweepGrace = %v, want 24h", TurnLeaseSweepGrace)
	}
	if StorePatience >= 0 {
		t.Fatalf("StorePatience = %v, must be negative", StorePatience)
	}
	want := LeaseWait{TTL: 300 * time.Second, Wait: 1800 * time.Second, Poll: time.Second, NoticeEvery: 15 * time.Second,
		Patience: 500 * time.Millisecond}
	got := DefaultLeaseWait()
	if got.TTL != want.TTL || got.Wait != want.Wait || got.Poll != want.Poll || got.NoticeEvery != want.NoticeEvery ||
		got.Patience != want.Patience || got.OnWait != nil || got.OnContended != nil {
		t.Fatalf("DefaultLeaseWait() = %+v, want %+v", got, want)
	}
}

// TestLeaseHolderForms verifies LeaseHolder formatting and HolderProcess parsing against valid and malformed keys.
func TestLeaseHolderForms(t *testing.T) {
	key := running.NewKey()
	for _, work := range []string{"turn-1", "turn:with:colons", ""} {
		holder := LeaseHolder(key, work)
		if holder != key+":"+work {
			t.Fatalf("LeaseHolder(%q, %q) = %q, want %q", key, work, holder, key+":"+work)
		}
		if got, ok := HolderProcess(holder); !ok || got != key {
			t.Fatalf("HolderProcess(%q) = %q, %v; want %q, true", holder, got, ok, key)
		}
	}
	shaped := "12-l2x3k9-0a1b2c3d-0-0123456789abcdef"
	if got, ok := HolderProcess(shaped + ":turn"); !ok || got != shaped {
		t.Fatalf("HolderProcess(%q) = %q, %v; want %q, true", shaped+":turn", got, ok, shaped)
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
			t.Errorf("HolderProcess(%q) = %q, true; want false", holder, got)
		}
	}
}

// TestAcquireTurnLeaseFirstWin verifies immediate return without notices or sleep when the first attempt succeeds.
func TestAcquireTurnLeaseFirstWin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{true}}
		var notices []time.Duration
		wait := leaseWait(10*time.Second, time.Second, 15*time.Second)
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won {
			t.Fatalf("AcquireTurnLease = %v, %v; want true, nil", won, err)
		}
		if len(script.tries) != 1 || len(notices) != 0 || time.Since(start) != 0 {
			t.Fatalf("tries=%d notices=%v elapsed=%v; want 1 try, 0 notices, 0s", len(script.tries), notices, time.Since(start))
		}
		if !slices.Equal(script.patience, []time.Duration{500 * time.Millisecond}) || script.ttls[0] != TurnLeaseTTL {
			t.Fatalf("patience=%v ttl=%v; want 500ms, %v", script.patience, script.ttls[0], TurnLeaseTTL)
		}
	})
}

// TestAcquireTurnLeaseEndedContext verifies that a canceled context prevents any lease attempt.
func TestAcquireTurnLeaseEndedContext(t *testing.T) {
	script := &leaseScript{outcomes: []any{true}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	won, err := AcquireTurnLease(ctx, script, "lease-root", "h", leaseWait(10*time.Second, time.Second, 15*time.Second))
	if err != nil || won || len(script.tries) != 0 {
		t.Fatalf("AcquireTurnLease = %v, %v after %d tries; want false, nil, 0", won, err, len(script.tries))
	}
}

// TestAcquireTurnLeaseEmptyArguments verifies immediate false return when session or holder is empty.
func TestAcquireTurnLeaseEmptyArguments(t *testing.T) {
	for _, pair := range [][2]string{{"", "h"}, {"lease-root", ""}} {
		script := &leaseScript{outcomes: []any{true}}
		won, err := AcquireTurnLease(t.Context(), script, pair[0], pair[1], DefaultLeaseWait())
		if err != nil || won || len(script.tries) != 0 {
			t.Fatalf("AcquireTurnLease(%q, %q) = %v, %v after %d tries; want false, nil, 0", pair[0], pair[1], won, err,
				len(script.tries))
		}
	}
}

// TestAcquireTurnLeasePollsAndNotices verifies polling cadence, NoticeEvery throttling, and deadline-clamped final sleep.
func TestAcquireTurnLeasePollsAndNotices(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{false, false, false, false, false, false, false, false, false, false}}
		var notices []time.Duration
		wait := leaseWait(2500*time.Millisecond, time.Second, 2*time.Second)
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || won {
			t.Fatalf("AcquireTurnLease = %v, %v; want false, nil", won, err)
		}
		want := []time.Duration{0, time.Second, 2 * time.Second, 2500 * time.Millisecond}
		if got := script.since(start); !slices.Equal(got, want) {
			t.Fatalf("tries at %v, want %v", got, want)
		}
		if time.Since(start) != 2500*time.Millisecond {
			t.Fatalf("elapsed = %v, want 2.5s", time.Since(start))
		}
		if want := []time.Duration{0, 2 * time.Second}; !slices.Equal(notices, want) {
			t.Fatalf("notices = %v, want %v", notices, want)
		}
	})
}

// TestAcquireTurnLeaseNoticeEveryMiss verifies NoticeEvery == 0 invokes OnWait on every miss.
func TestAcquireTurnLeaseNoticeEveryMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{false, false, true}}
		var notices []time.Duration
		wait := leaseWait(10*time.Second, 500*time.Millisecond, 0)
		wait.OnWait = func(waited time.Duration) { notices = append(notices, waited) }
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won {
			t.Fatalf("AcquireTurnLease = %v, %v; want true, nil", won, err)
		}
		if want := []time.Duration{0, 500 * time.Millisecond}; !slices.Equal(notices, want) || len(script.tries) != 3 {
			t.Fatalf("notices=%v tries=%d, want %v and 3", notices, len(script.tries), want)
		}
	})
}

// TestAcquireTurnLeaseZeroWait verifies Wait == 0 performs exactly one attempt without sleeping.
func TestAcquireTurnLeaseZeroWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{false, true}}
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", leaseWait(0, time.Second, 15*time.Second))
		if err != nil || won || len(script.tries) != 1 || time.Since(start) != 0 {
			t.Fatalf("AcquireTurnLease = %v, %v tries=%d elapsed=%v; want false, nil, 1, 0s", won, err,
				len(script.tries), time.Since(start))
		}
	})
}

// TestAcquireTurnLeaseContention verifies OnContended, jittered backoff, patience extension, and immediate return on non-contention errors.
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
			t.Fatalf("AcquireTurnLease = %v, %v; want true, nil", won, err)
		}
		if len(script.tries) != 2 || contended != 1 || len(notices) != 0 {
			t.Fatalf("tries=%d contended=%d notices=%v; want 2, 1, []", len(script.tries), contended, notices)
		}
		if want := []time.Duration{500 * time.Millisecond, 600 * time.Millisecond}; !slices.Equal(script.patience, want) {
			t.Fatalf("patience = %v, want %v", script.patience, want)
		}
		if pause := script.tries[1].Sub(script.tries[0]); pause < 20*time.Millisecond || pause > 150*time.Millisecond {
			t.Fatalf("contention pause = %v, want 20ms..150ms", pause)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		for _, kind := range []*fault.Kind{fault.ErrPermanent, fault.ErrTransient} {
			script := &leaseScript{outcomes: []any{&fault.StoreError{Kind: kind, Text: "disk I/O error"}, true}}
			start := time.Now()
			won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", leaseWait(10*time.Second, 100*time.Millisecond, 0))
			if won || !errors.Is(err, kind) {
				t.Fatalf("AcquireTurnLease = %v, %v; want error kind %v", won, err, kind)
			}
			if len(script.tries) != 1 || time.Since(start) != 0 {
				t.Fatalf("tries=%d elapsed=%v; want 1, 0s", len(script.tries), time.Since(start))
			}
		}
	})
}

// TestAcquireTurnLeaseStorePatience verifies StorePatience is preserved across contention retries.
func TestAcquireTurnLeaseStorePatience(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{outcomes: []any{fault.Contention("The session database is busy with another writer.", nil), true}}
		wait := leaseWait(10*time.Second, 100*time.Millisecond, 15*time.Second)
		wait.Patience = StorePatience
		won, err := AcquireTurnLease(t.Context(), script, "lease-root", "h", wait)
		if err != nil || !won || !slices.Equal(script.patience, []time.Duration{StorePatience, StorePatience}) {
			t.Fatalf("AcquireTurnLease = %v, %v patience=%v; want true, nil, [StorePatience StorePatience]", won, err, script.patience)
		}
	})
}

// TestAcquireTurnLeaseCallbackPanics verifies that panics in OnWait or OnContended do not abort polling.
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
			t.Fatalf("AcquireTurnLease = %v, %v; want true, nil", won, err)
		}
		if calls != 2 || len(script.tries) != 3 || script.tries[1].Sub(start) != 100*time.Millisecond {
			t.Fatalf("calls=%d tries=%v; want 2 calls and second try at 100ms", calls, script.since(start))
		}
	})
}

// TestAcquireTurnLeaseEndsWithContext verifies immediate exit when ctx expires mid-sleep.
func TestAcquireTurnLeaseEndsWithContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		script := &leaseScript{}
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		start := time.Now()
		won, err := AcquireTurnLease(ctx, script, "lease-root", "h", leaseWait(10*time.Second, time.Second, 15*time.Second))
		if err != nil || won || time.Since(start) != 1500*time.Millisecond {
			t.Fatalf("AcquireTurnLease = %v, %v elapsed=%v; want false, nil, 1.5s", won, err, time.Since(start))
		}
		if got, want := script.since(start), []time.Duration{0, time.Second}; !slices.Equal(got, want) {
			t.Fatalf("tries at %v, want %v", got, want)
		}
	})
}

// TestAcquireTurnLeaseWaitsForHolder verifies lease acquisition succeeds once the active holder releases.
func TestAcquireTurnLeaseWaitsForHolder(t *testing.T) {
	board := &leaseBoard{held: map[string]string{}}
	if won, err := board.TryTurnLease(t.Context(), "lease-root", "holder-a", TurnLeaseTTL, StorePatience); err != nil || !won {
		t.Fatalf("initial take = %v, %v; want true, nil", won, err)
	}
	if won, err := AcquireTurnLease(t.Context(), board, "lease-root", "holder-b", leaseWait(0, time.Second, 0)); err != nil || won {
		t.Fatalf("zero-wait while locked = %v, %v; want false, nil", won, err)
	}
	if err := board.ReleaseTurnLease(t.Context(), "lease-root", "holder-a"); err != nil {
		t.Fatal(err)
	}
	if won, err := AcquireTurnLease(t.Context(), board, "lease-root", "holder-b", leaseWait(0, time.Second, 0)); err != nil || !won {
		t.Fatalf("zero-wait after release = %v, %v; want true, nil", won, err)
	}
	synctest.Test(t, func(t *testing.T) {
		board := &leaseBoard{held: map[string]string{"lease-root": "holder-a"}}
		wait := leaseWait(time.Minute, time.Second, 0)
		wait.OnWait = func(time.Duration) { board.ReleaseTurnLease(t.Context(), "lease-root", "holder-a") }
		start := time.Now()
		won, err := AcquireTurnLease(t.Context(), board, "lease-root", "holder-b", wait)
		if err != nil || !won || time.Since(start) != time.Second || board.held["lease-root"] != "holder-b" {
			t.Fatalf("AcquireTurnLease = %v, %v elapsed=%v holder=%q; want holder-b after 1s", won, err, time.Since(start),
				board.held["lease-root"])
		}
	})
}
