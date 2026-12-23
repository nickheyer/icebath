package room

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// MemberGuard implements authority.MemberGuard by validating room membership, ownership, and task state
// inside an open rooms database transaction across the lifetime of a member session write.
type MemberGuard struct {
	store *Store
	guard Guard
	epoch int64
}

// Guarded constructs a MemberGuard checking guard at epoch against this Store.
func (s *Store) Guarded(guard Guard, epoch int64) *MemberGuard {
	return &MemberGuard{store: s, guard: guard, epoch: epoch}
}

// Ready ensures the rooms database is opened before holding the session store write lock.
func (g *MemberGuard) Ready(ctx context.Context) error {
	_, err := g.store.open(ctx)
	return err
}

// Hold begins a rooms transaction, validates guard for operation, and keeps the transaction open until release is called.
// Returns authority.MemberRefused on authorization or epoch failure, or ErrBusy if the lock wait expires.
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

// check opens a transaction and verifies guard inside it, rolling back immediately unless authorization succeeds.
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

// authorized verifies room authority, owner, membership, local profile, current home, and optional running/stopping task attempt.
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
