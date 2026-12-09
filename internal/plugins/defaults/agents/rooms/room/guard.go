package room

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// MemberGuard is the hosted room member check that a session write runs for an input a room member sends, over the rooms store: the
// check of the guard at the room host epoch, run inside a rooms write transaction that stays open until the session write ended, so no
// change of the room, its owner, its roster or its task commits between the check and the session write. It is the rooms store's
// authority.MemberGuard
type MemberGuard struct {
	store *Store
	guard Guard
	epoch int64
}

// Guarded returns the member check of the guard at the room host epoch, as the session write of an input the member sends runs it
func (s *Store) Guarded(guard Guard, epoch int64) *MemberGuard {
	return &MemberGuard{store: s, guard: guard, epoch: epoch}
}

// Ready opens the rooms store when it is not open yet, so opening it, which may set a damaged file aside and tell the user, never runs
// while the session store writer is held
func (g *MemberGuard) Ready(ctx context.Context) error {
	_, err := g.store.open(ctx)
	return err
}

// Hold runs the member check for the operation inside a rooms write transaction and, when the check passes, keeps that transaction open
// until release runs, which ends it without writing anything. A member the check refuses, also when the rooms fence refuses the epoch,
// is authority.MemberRefused. The writer is waited for as long as a rooms write waits for it, and ErrBusy tells it stayed held for that
// whole wait. Any other error is a failure of the rooms store. release is given only with a nil error, and running it more than once
// ends the transaction once
func (g *MemberGuard) Hold(ctx context.Context, operation string) (func(), error) {
	db, err := g.store.open(ctx)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	for {
		held, ok, err := g.check(ctx, db, operation)
		switch {
		case err == nil && ok:
			var once sync.Once
			return func() { once.Do(func() { held.Rollback() }) }, nil
		case err == nil || errors.Is(err, ErrAuthority):
			return nil, authority.MemberRefused()
		case !contended(err):
			return nil, plainly(g.store.path(), err)
		case time.Since(start) >= lockWait:
			return nil, ErrBusy
		}
		if err := pause(ctx); err != nil {
			return nil, err
		}
	}
}

// check begins the rooms write transaction and runs the member check inside it. It returns the transaction still open only when the
// check passed, and ends it on every other path
func (g *MemberGuard) check(ctx context.Context, db *sql.DB, operation string) (*sql.Tx, bool, error) {
	held, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	ok, err := authorized(ctx, held, g.store.self(), g.guard, g.epoch, operation)
	if err != nil || !ok {
		held.Rollback()
		return nil, false, err
	}
	return held, true, nil
}

// authorized runs the member check of the guard through the querier, behind the epoch fence. The stored room owner must equal the guard
// owner, the room must be live and hosted at the guard host and epoch, the member must sit in the room as a local member with the guard
// profile, and the member home must still be current. With a task, the task row must be the guarded task at the guarded try, answered by
// the guarded member, and running, or stopping for operations other than GuardSubmit and GuardExecute. It returns false at the first
// check that fails, and refuses ErrAuthority when the fence refuses
func authorized(ctx context.Context, q sqlitex.Querier, self string, guard Guard, epoch int64, operation string) (bool, error) {
	if err := fence(ctx, q, self, guard.Room, epoch); err != nil {
		return false, err
	}
	owner, owned, err := ownerOf(ctx, q, guard.Room)
	if err != nil || !owned || owner != guard.Owner {
		return false, err
	}
	found, present, err := roomOf(ctx, q, guard.Room)
	if err != nil || !present || !found.Live() || found.Authority != guard.Authority || found.Epoch != guard.Epoch {
		return false, err
	}
	member, seated := found.Member(guard.Member)
	if !seated || member.Remote() || member.Profile != guard.Profile || !guard.Current {
		return false, nil
	}
	if guard.Task == nil {
		return true, nil
	}
	task, err := scanTask(q.QueryRowContext(ctx, `SELECT `+taskColumns+` FROM tasks WHERE room_id = ? AND id = ?`, guard.Room,
		guard.Task.Task))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	running := task.Status == Running || task.Status == Stopping && operation != GuardSubmit && operation != GuardExecute
	return task.Identity == *guard.Task && task.Generation == guard.Generation && task.Work.Member == guard.Member && running, nil
}
