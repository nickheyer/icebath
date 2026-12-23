package room

import (
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
)

// testWriter reports whether another database connection can immediately acquire a write lock.
func testWriter(t *testing.T, s *Store) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+s.path()+"?_pragma=busy_timeout(0)")
	testOK(t, "opening second connection to rooms database", err)
	defer db.Close()
	conn, err := db.Conn(t.Context())
	testOK(t, "acquiring second connection", err)
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
		if !contended(err) {
			t.Fatalf("unexpected error acquiring write lock on second connection: %v", err)
		}
		return false
	}
	_, err = conn.ExecContext(t.Context(), "ROLLBACK")
	testOK(t, "releasing write lock on second connection", err)
	return true
}

// TestMemberGuard verifies store initialization in Ready, write-lock retention across Hold/release,
// and authorization failure handling across membership, authority, and task-status changes.
func TestMemberGuard(t *testing.T) {
	t.Run("passing guard holds write lock until release", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		_, err := os.Stat(s.path())
		testTrue(t, "rooms database does not exist before Ready", errors.Is(err, fs.ErrNotExist))
		var guard authority.MemberGuard = s.Guarded(Guard{Room: "room", Owner: "alice", Member: "ann", Profile: "default", Current: true,
			Epoch: 1}, 1)
		testOK(t, "calling Ready on guard", guard.Ready(ctx))
		_, err = os.Stat(s.path())
		testOK(t, "verifying rooms database created by Ready", err)
		made := testGuarded(t, s, "room")
		guard = s.Guarded(Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default",
			Current: true}, 1)
		release, err := guard.Hold(ctx, authority.GuardSubmit)
		testOK(t, "acquiring guard for seated member", err)
		testTrue(t, "held guard blocks other writers", !testWriter(t, s))
		release()
		testTrue(t, "released guard unblocks other writers", testWriter(t, s))
		release()
		testTrue(t, "duplicate release is a no-op", testWriter(t, s))
	})
	t.Run("rejected guard returns MemberRefused without holding write lock", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		seated := Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default", Current: true}
		for _, change := range []struct {
			what  string
			edit  func(*Guard)
			epoch int64
		}{
			{"different owner", func(g *Guard) { g.Owner = "bob" }, 1},
			{"non-member", func(g *Guard) { g.Member = "cat" }, 1},
			{"remote member", func(g *Guard) { g.Member, g.Profile = "rex", "" }, 1},
			{"stale member home", func(g *Guard) { g.Current = false }, 1},
			{"stale authority epoch", func(*Guard) {}, 2},
		} {
			guard := seated
			change.edit(&guard)
			release, err := s.Guarded(guard, change.epoch).Hold(ctx, authority.GuardSubmit)
			testRefused(t, "holding guard with "+change.what, err, authority.MemberRefused())
			testTrue(t, "rejected guard returns nil release for "+change.what, release == nil)
			testTrue(t, "rejected guard leaves write lock free for "+change.what, testWriter(t, s))
		}
		_, err := s.Guarded(seated, 0).Hold(ctx, authority.GuardSubmit)
		testRefused(t, "holding guard at epoch 0", err, ErrInvalid)
		testTrue(t, "epoch 0 fails validation rather than MemberRefused", !errors.Is(err, authority.MemberRefused()))
		_, err = s.Demote(ctx, "room", "install:elsewhere", 2)
		testOK(t, "demoting room to another icebath instance", err)
		_, err = s.Guarded(seated, 1).Hold(ctx, authority.GuardSubmit)
		testRefused(t, "holding guard after room demotion", err, authority.MemberRefused())
	})
	t.Run("task guard allows submit/execute only while running and control while stopping", func(t *testing.T) {
		s := testStore(t)
		ctx := t.Context()
		made := testGuarded(t, s, "room")
		said := testSay(t, s, made, "m1", "Hello.")
		lease, err := s.Acquire(ctx, made.Binding(), "proc", testHold)
		testOK(t, "acquiring room lease", err)
		task := testAdmit(t, s, 1, "ann", said)
		attempt, err := s.Start(ctx, task.Identity, lease, 0)
		testOK(t, "starting task", err)
		guard := s.Guarded(Guard{Room: "room", Owner: "alice", Authority: made.Authority, Epoch: 1, Member: "ann", Profile: "default",
			Current: true, Task: &task.Identity, Generation: attempt.Generation}, 1)
		release, err := guard.Hold(ctx, authority.GuardExecute)
		testOK(t, "holding guard for running task", err)
		release()
		_, err = s.BeginStop(ctx, task.Identity, "stop-1", 0)
		testOK(t, "beginning task stop", err)
		for _, operation := range []string{authority.GuardSubmit, authority.GuardExecute} {
			_, err = guard.Hold(ctx, operation)
			testRefused(t, "holding guard for stopping task on "+operation, err, authority.MemberRefused())
		}
		release, err = guard.Hold(ctx, "control")
		testOK(t, "holding guard for stopping task on control operation", err)
		release()
		testSame(t, "matching guard operation constants", GuardSubmit+GuardExecute, authority.GuardSubmit+
			authority.GuardExecute)
	})
}
