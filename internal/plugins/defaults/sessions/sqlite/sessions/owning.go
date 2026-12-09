package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// self returns this process's key among the processes in the settings folder, or an empty string when the process has no key
func (s *store) self() string {
	return s.registry.Key()
}

// alive reports whether the process with the key still runs
func (s *store) alive(key string) bool {
	if key == "" {
		return false
	}
	if key == s.self() {
		return true
	}
	return running.Live(s.config.Dir(), key)
}

// living returns the keys for all live processes in the settings folder. The list includes this process when this process has a key
func (s *store) living() []string {
	keys := running.Keys(s.config.Dir())
	if self := s.self(); self != "" && !slices.Contains(keys, self) {
		keys = append(keys, self)
	}
	return keys
}

// keyPID parses the leading PID from a running process key ("<pid>-..."), returning 0 when absent.
func keyPID(key string) int {
	head, _, ok := strings.Cut(key, "-")
	if !ok {
		return 0
	}
	pid, err := strconv.Atoi(head)
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// elsewhere returns the refusal for a write to the session that the process with the key owns or created
func (s *store) elsewhere(id, key string) error {
	process, found := running.Find(s.config.Dir(), key)
	process.Key = cmp.Or(process.Key, key)
	if !found && process.PID == 0 {
		process.PID = keyPID(key)
	}
	return &sessions.Elsewhere{Session: id, Owner: process}
}

// check verifies the owner for a write to the session and runs inside the write transaction. A session owned or created by another live
// process is refused with *Elsewhere, except during an explicit in-progress handoff. Once a previous owner or creator process exits, its
// dead lock is released so interrupted turns are marked lost and this process may reclaim or clean up the session. A write reserved for the
// process running the session is refused with ErrNotOwned when this process does not run the session.
func (s *store) check(ctx context.Context, tx *sql.Tx, id string, mine bool) error {
	var owner, createdBy, handoff string
	err := tx.QueryRowContext(ctx, `SELECT owner, created_by, COALESCE(handoff_state, '') FROM sessions WHERE id = ?`, id).Scan(&owner, &createdBy, &handoff)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	}
	if err != nil {
		return err
	}
	self := s.self()
	switch {
	case owner != "" && owner == self:
		return nil
	case owner != "" && s.alive(owner):
		// A write as the session's owner means this process ran it, so another took it over: writeWithin tells the registry
		if mine {
			s.lost.Store(true)
		}
		return s.elsewhere(id, owner)
	case owner != "":
		if err := s.release(ctx, tx, id, owner); err != nil {
			return err
		}
	}
	if createdBy != "" && createdBy != self && s.alive(createdBy) && handoff != "running" {
		if mine {
			s.lost.Store(true)
		}
		return s.elsewhere(id, createdBy)
	}
	if mine {
		s.lost.Store(true)
		return sessions.ErrNotOwned
	}
	return nil
}

// checkProfile verifies the owners before a change to all sessions in the profile and runs inside the change transaction. The change is
// refused with *Elsewhere while another live process owns one of those sessions. Sessions with dead owners are released. Sessions that this
// process owns remain with this process, because this process stopped them itself
func (s *store) checkProfile(ctx context.Context, tx *sql.Tx, profile string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, owner FROM sessions WHERE profile = ? AND owner <> ''`, profile)
	if err != nil {
		return err
	}
	type owned struct{ id, owner string }
	var found []owned
	for rows.Next() {
		var o owned
		if err := rows.Scan(&o.id, &o.owner); err != nil {
			rows.Close()
			return err
		}
		found = append(found, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	self := s.self()
	for _, o := range found {
		switch {
		case o.owner == self:
		case s.alive(o.owner):
			return s.elsewhere(o.id, o.owner)
		default:
			if err := s.release(ctx, tx, o.id, o.owner); err != nil {
				return err
			}
		}
	}
	return nil
}

// release clears the owner of the session that a dead process owned, then takes over the live epoch of that process with everything it
// held, inside the same write (takeover in epochs.go): the inputs its turns had started become unknown, its executions end or become
// unknown, its locks and leases go, its other sessions are released, and a late write of the process is refused as stale_epoch. A dead
// owner without a live epoch left nothing to settle, because it never began one or a takeover settled it already, so only its session is
// released here
func (s *store) release(ctx context.Context, tx *sql.Tx, id, owner string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET owner = '', owner_since = NULL WHERE id = ? AND owner = ?`, id, owner); err != nil {
		return err
	}
	return s.takeoverHolder(ctx, tx, owner)
}

// releaseAll clears the owner of every session that the dead process with the key owned. The takeover of the process's epoch runs it,
// after it settled the turns the epoch had started
func releaseAll(ctx context.Context, tx *sql.Tx, owner string) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET owner = '', owner_since = NULL WHERE owner = ?`, owner)
	return err
}

func (s *store) Own(ctx context.Context, id string) error {
	self := s.self()
	if self == "" {
		return sessions.ErrNoProcess
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		var owner, createdBy, handoff string
		err := tx.QueryRowContext(ctx, `SELECT owner, created_by, COALESCE(handoff_state, '') FROM sessions WHERE id = ?`, id).Scan(&owner, &createdBy, &handoff)
		if errors.Is(err, sql.ErrNoRows) {
			return sessions.ErrNotFound
		}
		if err != nil {
			return err
		}
		switch {
		case owner == self:
			return nil
		case owner != "" && s.alive(owner):
			return s.elsewhere(id, owner)
		case owner != "":
			if err := s.release(ctx, tx, id, owner); err != nil {
				return err
			}
		}
		// Sessions created by another live process stay isolated from this process until that process exits
		// or an explicit user handoff transfers the session here.
		if createdBy != "" && createdBy != self && s.alive(createdBy) && handoff != "running" {
			return s.elsewhere(id, createdBy)
		}
		_, err = tx.ExecContext(ctx, `UPDATE sessions SET owner = ?, owner_since = ?, created_by = ? WHERE id = ?`, self, now(), self, id)
		return err
	})
	if err == nil {
		s.changed(id)
		s.registry.Owning()
	}
	return err
}

func (s *store) Disown(ctx context.Context, id string) error {
	self := s.self()
	if self == "" {
		return nil
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET owner = '', owner_since = NULL WHERE id = ? AND owner = ?`, id, self)
		return err
	})
	if err == nil {
		s.changed(id)
		s.registry.Owning()
	}
	return err
}

func (s *store) Owned(ctx context.Context, profile string) ([]*sessionsv1.Session, error) {
	keys := s.living()
	if len(keys) == 0 {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	where, args := ownedSQL("s", keys)
	if profile != "" {
		where, args = where+" AND s.profile = ?", append(args, profile)
	}
	rows, err := db.QueryContext(ctx, `SELECT `+columns+` FROM sessions s WHERE `+where+` ORDER BY s.owner_since`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*sessionsv1.Session
	for rows.Next() {
		session, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, session)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.owners(out...)
	return out, nil
}

// OwnedElsewhere counts sessions that other live processes run, without subagents when top is set.
// A profile narrows the count to that profile.
func (s *store) OwnedElsewhere(ctx context.Context, profile string, top bool) (int, error) {
	self := s.self()
	keys := slices.DeleteFunc(s.living(), func(key string) bool { return key == self })
	if len(keys) == 0 {
		return 0, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	where, args := ownedSQL("s", keys)
	if profile != "" {
		where, args = where+" AND s.profile = ?", append(args, profile)
	}
	if top {
		// A subagent belongs to its parent's turn, while a branch, a fork or a continuation counts as a session
		where += " AND COALESCE(s.relation, '') <> '" + sessions.RelationSubagent + "'"
	}
	var count int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s WHERE `+where, args...).Scan(&count)
	return count, err
}

// owners fills in the current owner process for each session: live owners and live foreign creators are described with their process
// details, idle sessions created by this process have Owner cleared, and dead owners and creators are cleared so the sessions can be
// reclaimed or cleaned up.
func (s *store) owners(list ...*sessionsv1.Session) {
	self := s.self()
	for _, session := range list {
		owner := session.GetOwner()
		if owner.GetProcess() == "" {
			session.Owner = nil
			continue
		}
		if owner.GetProcess() == self {
			if owner.GetSince() == nil {
				session.Owner = nil
				continue
			}
			owner.Here = true
			if me := s.registry.Self(); me != nil {
				p := me.Process()
				owner.Pid, owner.Purpose, owner.Host = int32(p.PID), p.Purpose, p.Host
			}
			continue
		}
		process, found := running.Find(s.config.Dir(), owner.GetProcess())
		if !found || !running.Live(s.config.Dir(), owner.GetProcess()) {
			session.Owner = nil
			continue
		}
		owner.Here = false
		owner.Pid, owner.Purpose, owner.Host = int32(process.PID), process.Purpose, process.Host
	}
}
