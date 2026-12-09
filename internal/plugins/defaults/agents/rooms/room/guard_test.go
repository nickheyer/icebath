package room

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
)

// testWriter reports whether another connection to the rooms file can take the rooms writer at once, without waiting
func testWriter(t *testing.T, s *Store) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+s.path()+"?_pragma=busy_timeout(0)")
	testOK(t, "opening another connection to the rooms file", err)
	defer db.Close()
	conn, err := db.Conn(t.Context())
	testOK(t, "taking the other connection", err)
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		if !contended(err) {
			t.Fatalf("taking the rooms writer on the other connection failed for another reason: %v", err)
		}
		return false
	}
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	testOK(t, "letting the rooms writer go on the other connection", err)
	return true
}

// The member guard is the rooms store's authority.MemberGuard: it opens the store before the session write, holds the rooms writer from a
// check that passed until release, and answers a member the check refuses, also at a stale epoch, with the member refusal
func TestMemberGuard(t *testing.T) {
	t.Run("a guard that passes holds the rooms writer until release", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, err := os.Stat(s.path())
		testTrue(t, "the rooms file is not made before the guard is ready", errors.Is(err, fs.ErrNotExist))
		var guard authority.MemberGuard = s.Guarded(Guard{Room: "room", Owner: "alice", Member: "ann", Profile: "default", Current: true,
			Epoch: 1}, 1)
		testOK(t, "readying the guard", guard.Ready(ctx))
		_, err = os.Stat(s.path())
		testOK(t, "finding the rooms file the ready guard opened", err)
		made := testGuarded(t, s, "room")
		guard = s.Guarded(Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default",
			Current: true}, 1)
		release, err := guard.Hold(ctx, authority.GuardSubmit)
		testOK(t, "holding the guard of a seated member", err)
		testTrue(t, "the held guard keeps every other writer out", !testWriter(t, s))
		release()
		testTrue(t, "a released guard lets another writer in", testWriter(t, s))
		release()
		testTrue(t, "releasing the guard again changes nothing", testWriter(t, s))
	})
	t.Run("a member the check refuses is the member refusal, and the writer stays free", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		seated := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		for _, change := range []struct {
			what  string
			edit  func(*Guard)
			epoch int64
		}{
			{"another owner", func(g *Guard) { g.Owner = "bob" }, 1},
			{"a member without a seat", func(g *Guard) { g.Member = "cat" }, 1},
			{"a remote member", func(g *Guard) { g.Member, g.Profile = "rex", "" }, 1},
			{"a stale member home", func(g *Guard) { g.Current = false }, 1},
			{"a stale epoch, which the fence refuses", func(*Guard) {}, 2},
		} {
			guard := seated
			change.edit(&guard)
			release, err := s.Guarded(guard, change.epoch).Hold(ctx, authority.GuardSubmit)
			testRefused(t, "holding the guard of "+change.what, err, authority.MemberRefused())
			testTrue(t, "a refused guard gives no release for "+change.what, release == nil)
			testTrue(t, "a refused guard keeps no writer for "+change.what, testWriter(t, s))
		}
		_, err := s.Guarded(seated, 0).Hold(ctx, authority.GuardSubmit)
		testRefused(t, "holding a guard at epoch 0", err, ErrInvalid)
		testTrue(t, "a guard at epoch 0 is a failure, never a member refusal", !errors.Is(err, authority.MemberRefused()))
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "giving the room up to another icebath", err)
		_, err = s.Guarded(seated, 1).Hold(ctx, authority.GuardSubmit)
		testRefused(t, "holding the guard once another icebath hosts the room", err, authority.MemberRefused())
	})
	t.Run("a guarded task passes while it runs, and while it stops for operations past submit and execute", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "taking the room lease", err)
		task := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting the task", err)
		guard := s.Guarded(Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default",
			Current: true, Task: &task.Identity, Generation: attempt.Generation}, 1)
		release, err := guard.Hold(ctx, authority.GuardExecute)
		testOK(t, "holding the guard of the running task", err)
		release()
		_, err = s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "asking the task to stop", err)
		for _, operation := range []string{authority.GuardSubmit, authority.GuardExecute} {
			_, err = guard.Hold(ctx, operation)
			testRefused(t, "holding the guard of the stopping task for "+operation, err, authority.MemberRefused())
		}
		release, err = guard.Hold(ctx, "control")
		testOK(t, "holding the guard of the stopping task for another operation", err)
		release()
		testSame(t, "the operation names of the store and the contract", GuardSubmit+GuardExecute, authority.GuardSubmit+
			authority.GuardExecute)
	})
}
