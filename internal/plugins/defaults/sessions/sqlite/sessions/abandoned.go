package sessions

import (
	"context"
	"database/sql"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// heldElsewhere lists the processes other than ?1 that the owner column names on open sessions.
const heldElsewhere = `SELECT DISTINCT owner FROM sessions WHERE owner <> '' AND owner <> ?1 AND ended_at IS NULL`

// leftBehindSQL lists each open session an owner left without releasing it, with that owner's key, when no process but ?1 holds it now:
// not a subagent's session, which belongs to its parent's turn, and not one with a stored viewer close (?2 is closePrefix), which the
// owner rearms from that record.
const leftBehindSQL = `SELECT s.id, s.abandoned_by FROM sessions s WHERE s.abandoned_by <> '' AND s.ended_at IS NULL
	AND s.owner IN ('', ?1) AND s.relation <> '` + sessions.RelationSubagent + `'
	AND NOT EXISTS (SELECT 1 FROM state_meta c WHERE c.key = ?2 || s.id) ORDER BY s.id`

// Abandoned returns the IDs of the open sessions whose owning process stopped while it held them without releasing them (a crash or a
// kill, so no stop stored an end for them), and that no other running process holds. Subagent sessions and sessions with a stored viewer
// close are left out, and so is a session whose recorded owner still runs.
//
// It writes nothing except where a session still names an owner that is not running: that owner is released as any write that meets it
// releases it (its epoch taken over, its sessions recorded as abandoned), in one transaction that judges each owner once, so a server
// starting beside this one on the same folder never loses a session it holds. Liveness is running.Live's verdict (process ID with
// start time in this PID namespace, the lock file otherwise), and an owner whose liveness cannot be judged counts as running. No
// database file means no sessions.
func (s *store) Abandoned(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := s.file()
	if err != nil {
		return nil, err
	}
	if !fsx.IsFile(path) {
		return nil, nil
	}
	self := s.self()
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, heldElsewhere, self)
	if err != nil {
		done()
		return nil, err
	}
	others, err := collect(rows)
	if err != nil || len(others) > 0 {
		done()
		if err != nil {
			return nil, err
		}
		return s.releaseAbandoned(ctx, self)
	}
	defer done()
	return s.leftBehind(ctx, db, self, s.verdicts())
}

// releaseAbandoned releases, in one write transaction, every owner of an open session that is not running, judged once per owner, and
// returns the sessions left behind as Abandoned reads them in that transaction.
func (s *store) releaseAbandoned(ctx context.Context, self string) ([]string, error) {
	var ids, released []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		ids, released = nil, nil
		alive := s.verdicts()
		rows, err := tx.QueryContext(ctx, heldElsewhere, self)
		if err != nil {
			return err
		}
		owners, err := collect(rows)
		if err != nil {
			return err
		}
		for _, owner := range owners {
			if err := ctx.Err(); err != nil {
				return err
			}
			if alive(owner) {
				continue
			}
			rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE owner = ?`, owner)
			if err != nil {
				return err
			}
			held, err := collect(rows)
			if err != nil {
				return err
			}
			if err := releaseAll(ctx, tx, owner); err != nil {
				return err
			}
			if err := s.takeoverHolder(ctx, tx, owner); err != nil {
				return err
			}
			released = append(released, held...)
		}
		ids, err = s.leftBehind(ctx, tx, self, alive)
		return err
	})
	if err != nil {
		return nil, err
	}
	if len(released) > 0 {
		s.changed(released...)
	}
	return ids, nil
}

// leftBehind reads the open sessions an owner left behind (leftBehindSQL) through q, dropping each whose recorded owner alive reports
// running again: its lock was taken back, so it may still hold the session's work.
func (s *store) leftBehind(ctx context.Context, q querier, self string, alive func(key string) bool) ([]string, error) {
	rows, err := q.QueryContext(ctx, leftBehindSQL, self, closePrefix)
	if err != nil {
		return nil, err
	}
	type left struct{ id, by string }
	var found []left
	for rows.Next() {
		var l left
		if err := rows.Scan(&l.id, &l.by); err != nil {
			rows.Close()
			return nil, err
		}
		found = append(found, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var ids []string
	for _, l := range found {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !alive(l.by) {
			ids = append(ids, l.id)
		}
	}
	return ids, nil
}

// verdicts returns a liveness judge that asks s.alive once per process key and answers every later question about that key the same.
func (s *store) verdicts() func(key string) bool {
	judged := map[string]bool{}
	return func(key string) bool {
		alive, ok := judged[key]
		if !ok {
			alive = s.alive(key)
			judged[key] = alive
		}
		return alive
	}
}
