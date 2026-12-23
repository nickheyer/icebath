package server

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// Verify passSteers transfers admitted steers into terminal steering, reverts on write failure, and settles with the turn claim.
func TestSteersPassToTheClaimOfTheRunningTurn(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	running := func(c *turnClaim) {
		r.mu.Lock()
		r.claimed = c
		r.mu.Unlock()
	}
	defer running(nil)
	admitSteer := func(text string) (authority.Admission, string) {
		t.Helper()
		row := rig.admit(t, rig.local(), map[string]any{"text": text})
		return row, keyOf(row)
	}
	reads := func(id string, status authority.AdmissionStatus, outcome authority.AdmissionOutcome) authority.Admission {
		t.Helper()
		got := rig.row(t, id)
		if got.Status != status || got.Outcome != outcome {
			t.Fatalf("steer %s: status=%s outcome=%q, want %s %q", id, got.Status, got.Outcome, status, outcome)
		}
		return got
	}

	first := rig.claim(t, "the first ask")
	running(first)
	row, key := admitSteer("look at the tests too")
	claim, passed := rig.a.passSteers(rig.store, r, []string{key})
	if claim != first || passed[key] != row.ID {
		t.Fatalf("passSteers = %v, want row %s on first claim", passed, row.ID)
	}
	if got := reads(row.ID, authority.AdmissionTerminal, authority.OutcomeSteering); got.Fence() != first.fence {
		t.Fatalf("passed steer fence = %+v, want %+v", got.Fence(), first.fence)
	}
	if got := first.passed(); len(got) != 1 || got[row.ID] {
		t.Fatalf("claim transfers = %v, want undelivered row %s", got, row.ID)
	}
	// Simulate message write failure and verify the steer reverts to the queue.
	rig.a.revertSteers(rig.store, r, claim, passed)
	if got := reads(row.ID, authority.AdmissionQueued, ""); got.Generation != 0 || got.Seq != row.Seq {
		t.Fatalf("reverted steer generation=%d seq=%d, want 0 at %d", got.Generation, got.Seq, row.Seq)
	}
	if got := first.passed(); len(got) != 0 {
		t.Fatalf("claim transfers = %v after revert, want empty", got)
	}
	claim, passed = rig.a.passSteers(rig.store, r, []string{key})
	deliveredSteers(claim, passed)
	if _, err := rig.store.Ledger().Settle(ctx, first.fence, first.admission, authority.OutcomeCompleted, nil, first.passed(), nil); err != nil {
		t.Fatal(err)
	}
	reads(row.ID, authority.AdmissionTerminal, authority.OutcomeSteered)

	second := rig.claim(t, "the second ask")
	running(second)
	readRow, readKey := admitSteer("stop after this")
	unread, unreadKey := admitSteer("and then this")
	claim, passed = rig.a.passSteers(rig.store, r, []string{readKey, unreadKey})
	if len(passed) != 2 {
		t.Fatalf("passSteers = %v, want 2 passed steers", passed)
	}
	deliveredSteers(claim, map[string]string{readKey: passed[readKey]})
	if status, err := rig.store.Ledger().MarkUnknown(ctx, second.fence, second.admission, second.passed()); err != nil ||
		status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	reads(readRow.ID, authority.AdmissionTerminal, authority.OutcomeInterrupted)
	if got := reads(unread.ID, authority.AdmissionQueued, ""); got.Generation != 0 || got.Seq != unread.Seq {
		t.Fatalf("unread steer generation=%d seq=%d, want 0 at %d", got.Generation, got.Seq, unread.Seq)
	}
	// Finished claims cannot accept additional steers.
	if _, passed := rig.a.passSteers(rig.store, r, []string{unreadKey}); len(passed) != 0 {
		t.Fatalf("inactive claim unexpectedly accepted %v", passed)
	}
	running(nil)
	if claim, passed := rig.a.passSteers(rig.store, r, []string{unreadKey}); claim != nil || len(passed) != 0 {
		t.Fatalf("run without claim unexpectedly passed %v", passed)
	}
	reads(unread.ID, authority.AdmissionQueued, "")
}

// Verify steers read during a turn settle with that turn as steered or interrupted without starting a separate turn.
func TestAReadSteerSettlesWithItsTurn(t *testing.T) {
	for _, c := range []struct {
		name    string
		stopped bool
		want    authority.AdmissionOutcome
	}{
		{"completed", false, authority.OutcomeSteered},
		{"stopped", true, authority.OutcomeInterrupted},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := ledgered(t, false)
			ctx := t.Context()
			rig.run(t)
			release := rig.wire.hold()
			defer release()
			if err := rig.a.wrote(ctx, rig.id, writing{text: "the first ask", surface: "tui", turn: newTicket()}); err != nil {
				t.Fatal(err)
			}
			rig.wire.next(t)
			if taken, why := rig.a.Steer(ctx, rig.id, "", "look at the docs too"); !taken {
				t.Fatalf("Steer rejected: %s", why)
			}
			ended := authority.OutcomeCompleted
			if c.stopped {
				ended = authority.OutcomeInterrupted
				// Hold the request that reads the steer, then stop the turn.
				reading := rig.wire.hold()
				defer reading()
				release()
				rig.wire.next(t)
				if err := rig.a.Stop(rig.id); err != nil {
					t.Fatal(err)
				}
			} else {
				release()
			}
			rows := rig.until(t, "the steer settled with its turn", func(rows []authority.Admission) bool {
				return settled("look at the docs too", c.want)(rows) && settled("the first ask", ended)(rows)
			})
			if row := saying(rows, "look at the docs too"); row.Attempts != 0 || len(rows) != 2 {
				t.Errorf("unexpected steer ledger rows: %s", described(rows))
			}
		})
	}
}
