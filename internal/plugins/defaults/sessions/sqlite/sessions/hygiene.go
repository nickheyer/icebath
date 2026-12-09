package sessions

import (
	"context"
	"database/sql"
)

// IncrementHygiene adds one failed cleanup to the streak of the chat with the key and reads the new streak back, in one write, so two
// processes that count at once read two consecutive values. An empty key answers 1 and writes nothing.
func (c coordination) IncrementHygiene(ctx context.Context, key string) (int, error) {
	if key == "" {
		return 1, nil
	}
	var streak int
	err := c.s.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_hygiene_state (session_key, failure_streak) VALUES (?, 1)
			ON CONFLICT (session_key) DO UPDATE SET failure_streak = failure_streak + 1`, key); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT failure_streak FROM gateway_hygiene_state WHERE session_key = ?`, key).Scan(&streak)
	})
	return streak, err
}

// ResetHygiene deletes the streak of the chat with the key, after a cleanup shortened the chat. An empty key writes nothing.
func (c coordination) ResetHygiene(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	return c.s.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM gateway_hygiene_state WHERE session_key = ?`, key)
		return err
	})
}

// HygieneStreaks maps each chat key that starts with the namespace and has a streak above zero to its streak. SQLite measures both the
// namespace and the start of each key in characters, so a namespace with letters outside ASCII finds exactly its own keys.
func (c coordination) HygieneStreaks(ctx context.Context, namespace string) (map[string]int, error) {
	s := c.s
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_key, failure_streak FROM gateway_hygiene_state WHERE substr(session_key, 1, length(?)) = ?
		AND failure_streak > 0`, namespace, namespace)
	if err != nil {
		return nil, translate(s.path, err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var key string
		var streak int
		if err := rows.Scan(&key, &streak); err != nil {
			return nil, translate(s.path, err)
		}
		out[key] = streak
	}
	if err := rows.Err(); err != nil {
		return nil, translate(s.path, err)
	}
	return out, nil
}
