package server

import (
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// The input of a user's steer passes to the claim of the running turn before the message that delivers it is written: terminal steering
// under the claim's fence, queued again at its place when the message could not be written, and decided by the settlement of the claim,
// steered once the turn completed with its text read, interrupted when the turn did not complete, and queued again when its text was
// never read. A claim whose turn no longer runs and a run with no claimed turn pass nothing, and the input stays queued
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
			t.Fatalf("the steer %s reads %s %q, want %s %q", id, got.Status, got.Outcome, status, outcome)
		}
		return got
	}

	first := rig.claim(t, "the first ask")
	running(first)
	row, key := admitSteer("look at the tests too")
	claim, passed := rig.a.passSteers(rig.store, r, []string{key})
	if claim != first || passed[key] != row.ID {
		t.Fatalf("passSteers passed %v, want the row %s to the running claim", passed, row.ID)
	}
	if got := reads(row.ID, authority.AdmissionTerminal, authority.OutcomeSteering); got.Fence() != first.fence {
		t.Fatalf("the passed steer is bound to %+v, want the claim's fence %+v", got.Fence(), first.fence)
	}
	if got := first.passed(); len(got) != 1 || got[row.ID] {
		t.Fatalf("the claim holds the transfers %v, want the row with its text not read yet", got)
	}
	// The message that was to deliver the steer could not be written, so its input waits at its place in the queue again
	rig.a.revertSteers(rig.store, r, claim, passed)
	if got := reads(row.ID, authority.AdmissionQueued, ""); got.Generation != 0 || got.Seq != row.Seq {
		t.Fatalf("the steer queued again holds generation %d at place %d, want none at %d", got.Generation, got.Seq, row.Seq)
	}
	if got := first.passed(); len(got) != 0 {
		t.Fatalf("the claim holds the transfers %v after the steer was queued again", got)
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
		t.Fatalf("passSteers passed %v, want both steers", passed)
	}
	deliveredSteers(claim, map[string]string{readKey: passed[readKey]})
	if status, err := rig.store.Ledger().MarkUnknown(ctx, second.fence, second.admission, second.passed()); err != nil ||
		status != authority.AdmissionUnknown {
		t.Fatalf("MarkUnknown() = %s, %v", status, err)
	}
	reads(readRow.ID, authority.AdmissionTerminal, authority.OutcomeInterrupted)
	if got := reads(unread.ID, authority.AdmissionQueued, ""); got.Generation != 0 || got.Seq != unread.Seq {
		t.Fatalf("the unread steer holds generation %d at place %d, want none at %d", got.Generation, got.Seq, unread.Seq)
	}
	// The turn of the claim no longer runs, so the ledger passes nothing to it
	if _, passed := rig.a.passSteers(rig.store, r, []string{unreadKey}); len(passed) != 0 {
		t.Fatalf("a claim whose turn no longer runs took %v", passed)
	}
	running(nil)
	if claim, passed := rig.a.passSteers(rig.store, r, []string{unreadKey}); claim != nil || len(passed) != 0 {
		t.Fatalf("a run with no claimed turn passed %v", passed)
	}
	reads(unread.ID, authority.AdmissionQueued, "")
}

// A user's steer that the running turn reads settles with that turn and never runs as a turn of its own: steered once the turn
// completed, interrupted when the turn was stopped after it read the steer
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
				t.Fatalf("the steer was not taken: %s", why)
			}
			ended := authority.OutcomeCompleted
			if c.stopped {
				ended = authority.OutcomeInterrupted
				// The request of the step that reads the steer waits, and the turn is stopped there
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
				t.Errorf("the read steer left %s", described(rows))
			}
		})
	}
}
