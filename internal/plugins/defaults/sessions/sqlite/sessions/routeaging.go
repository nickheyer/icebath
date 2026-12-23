package sessions

import (
	"context"
	"database/sql"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// IdleRoutes lists routing rows last written before cutoff, oldest first, up to limit (all when limit <= 0).
func (s *store) IdleRoutes(ctx context.Context, cutoff time.Time, limit int) ([]sessions.IdleRoute, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	if limit <= 0 {
		limit = -1
	}
	rows, err := db.QueryContext(ctx, `SELECT scope, session_key, entry_json, updated_at FROM gateway_routing WHERE updated_at < ?
		ORDER BY updated_at, scope, session_key LIMIT ?`, seconds(cutoff), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessions.IdleRoute
	for rows.Next() {
		var route sessions.IdleRoute
		if err := rows.Scan(&route.Scope, &route.Key, &route.Entry, &route.Stamp); err != nil {
			return nil, err
		}
		route.Updated = fromSeconds(route.Stamp)
		out = append(out, route)
	}
	return out, rows.Err()
}

// DropIdleRoute deletes route when its row still carries the write time it was listed with.
func (s *store) DropIdleRoute(ctx context.Context, route sessions.IdleRoute) (bool, error) {
	dropped := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		n, err := rowsChanged(ctx, tx, `DELETE FROM gateway_routing WHERE scope = ? AND session_key = ? AND updated_at = ?`, route.Scope,
			route.Key, route.Stamp)
		dropped = n > 0
		return err
	})
	return dropped, err
}
