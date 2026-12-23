package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// routing implements full-scope route replacement, retirement checks, route lookup, and route cleanup.
type routing struct{ s *store }

// Routes returns all entries in scope keyed by session_key.
func (s *store) Routes(ctx context.Context, scope string) (map[string]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_key, entry_json FROM gateway_routing WHERE scope = ?`, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var key, entry string
		if err := rows.Scan(&key, &entry); err != nil {
			return nil, err
		}
		out[key] = entry
	}
	return out, rows.Err()
}

// SetRoute stores entry under key in scope, ignoring empty keys/entries,
// rejecting invalid JSON, and skipping entries targeting retired sessions.
func (s *store) SetRoute(ctx context.Context, scope, key, entry string) error {
	if key == "" || entry == "" {
		return nil
	}
	if err := entryJSON(entry); err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx) error {
		retired, err := entryRetired(ctx, tx, entry)
		if err != nil || retired {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (scope, session_key) DO UPDATE SET entry_json = excluded.entry_json, updated_at = excluded.updated_at`, scope, key, entry,
			now())
		return err
	})
}

func (s *store) DeleteRoute(ctx context.Context, scope, key string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM gateway_routing WHERE scope = ? AND session_key = ?`, scope, key)
		return err
	})
}

func (s *store) PeerSession(ctx context.Context, source string, peer *sessionsv1.Peer) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	var id string
	err = db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE surface = ? AND chat_id = ? AND COALESCE(thread_id, '') = ?
		AND (? = '' OR COALESCE(user_id, '') = ?) AND (? = '' OR COALESCE(chat_type, '') = ?) AND COALESCE(end_reason, '') <> 'compression'
		ORDER BY started_at DESC LIMIT 1`, source, peer.GetChatId(), peer.GetThreadId(), peer.GetUserId(), peer.GetUserId(), peer.GetChatType(),
		peer.GetChatType()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ReplaceRoutes atomically replaces all routes in scope in saveBatch chunks,
// omitting entries targeting retired sessions and returning the skipped keys.
func (r routing) ReplaceRoutes(ctx context.Context, scope string, entries map[string]string) ([]string, error) {
	keys := []string{}
	for key, entry := range entries {
		if key == "" || entry == "" {
			continue
		}
		if err := entryJSON(entry); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	slices.Sort(keys)
	batches, err := routeBatches(keys, entries, saveBatch)
	if err != nil {
		return nil, err
	}
	sent, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	var retired []string
	err = r.s.write(ctx, func(tx *sql.Tx) error {
		retired = []string{}
		horizon := fenceHorizon()
		for _, batch := range batches {
			var found string
			if err := tx.QueryRowContext(ctx, batchRetired, batch, horizon).Scan(&found); err != nil {
				return err
			}
			var batchKeys []string
			if err := json.Unmarshal([]byte(found), &batchKeys); err != nil {
				return err
			}
			retired = append(retired, batchKeys...)
		}
		skipped, err := json.Marshal(retired)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, saveDelete, scope, string(sent), string(skipped)); err != nil {
			return err
		}
		at := now()
		for _, batch := range batches {
			if _, err := tx.ExecContext(ctx, saveUpsert, scope, at, batch, string(skipped)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(retired)
	return retired, nil
}

// RouteRetired reports whether saving entry would be skipped due to a retired target session.
func (r routing) RouteRetired(ctx context.Context, entry string) (bool, error) {
	if err := entryJSON(entry); err != nil {
		return false, err
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return entryRetired(ctx, db, entry)
}

// RouteFor returns the routing entry targeting session, or nil if session is empty or unrouted.
func (r routing) RouteFor(ctx context.Context, session string) (map[string]any, error) {
	if session == "" {
		return nil, nil
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return routeFor(ctx, db, session)
}

// SweepRoutes deletes all routing rows targeting any ID in ids and returns the removed count.
func (r routing) SweepRoutes(ctx context.Context, ids []string) (int, error) {
	named := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			named = append(named, id)
		}
	}
	slices.Sort(named)
	named = slices.Compact(named)
	if len(named) == 0 {
		return 0, nil
	}
	db, done, err := r.s.read(ctx)
	if err != nil {
		return 0, err
	}
	found, err := routesNaming(ctx, db, named)
	done()
	if err != nil || found == 0 {
		return 0, err
	}
	var dropped int64
	err = r.s.write(ctx, func(tx *sql.Tx) error {
		var err error
		dropped, err = dropRoutes(ctx, tx, named)
		return err
	})
	if err != nil {
		return 0, err
	}
	return int(dropped), nil
}
