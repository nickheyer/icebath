package board

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Valid subscription delivery modes.
var modes = []string{ModeNotify, ModeBoth, ModeWake}

// SQL columns matching scanSubscription field order.
const subscriptionColumns = "task_id, place, chat, thread, kind, person, scope, profile, mode, created_at, seen, pinged, failures, author"

// SQL WHERE predicate matching a subscription composite primary key.
const subscriptionKey = "task_id = ? AND place = ? AND chat = ? AND thread = ?"

// key returns SQL parameters matching subscriptionKey.
func (sub Subscription) key() []any {
	return []any{sub.Task, sub.Place, sub.Chat, sub.Thread}
}

// scanSubscription scans a row selected with subscriptionColumns into a Subscription.
func scanSubscription(row scanner) (Subscription, error) {
	var sub Subscription
	var created int64
	var author string
	err := row.Scan(&sub.Task, &sub.Place, &sub.Chat, &sub.Thread, &sub.Kind, &sub.Person, &sub.Scope, &sub.Profile, &sub.Mode, &created,
		&sub.Seen, &sub.Pinged, &sub.Failures, &author)
	if err != nil {
		return Subscription{}, err
	}
	sub.Created, sub.By = time.Unix(created, 0), authorOf(author)
	return sub, nil
}

// Subscribe inserts or updates a subscription, returning whether a new row was created. When a chat sender (sub.By) updates
// an existing subscription, triggered wakes switch to that sender. Local users preserve the existing sender.
func (s *Store) Subscribe(ctx context.Context, sub Subscription) (bool, error) {
	sub.Place, sub.Chat, sub.Thread = strings.TrimSpace(sub.Place), strings.TrimSpace(sub.Chat), strings.TrimSpace(sub.Thread)
	sub.Profile, sub.Person, sub.Scope = strings.TrimSpace(sub.Profile), strings.TrimSpace(sub.Person), strings.TrimSpace(sub.Scope)
	kind, mode := strings.TrimSpace(sub.Kind), strings.TrimSpace(sub.Mode)
	switch {
	case sub.Place == "" || sub.Chat == "":
		return false, errors.New("Subscription requires a target chat or session.")
	case sub.Profile == "":
		return false, errors.New("Subscription requires a profile.")
	case mode != "" && !slices.Contains(modes, mode):
		return false, fmt.Errorf("Subscription mode must be one of %s, got %s.", strs.Or(modes), mode)
	}
	added := false
	err := s.write(ctx, func(t *tx) error {
		if _, err := t.task(sub.Task); err != nil {
			return err
		}
		by := authorText(sub.By)
		made, err := t.Exec(`INSERT OR IGNORE INTO subscriptions (task_id, place, chat, thread, kind, person, scope, profile, mode, `+
			`created_at, seen, author) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (SELECT COALESCE(MAX(id), 0) FROM task_events WHERE task_id = ?), `+
			`?)`, sub.Task, sub.Place, sub.Chat, sub.Thread, cmp.Or(kind, "dm"), sub.Person, sub.Scope, sub.Profile, cmp.Or(mode, ModeNotify),
			t.now.Unix(), sub.Task, by)
		if err != nil {
			return err
		}
		n, err := made.RowsAffected()
		if err != nil {
			return err
		}
		if added = n > 0; added {
			return nil
		}
		// Update kind, mode, and scope, preserve existing person/profile if set, and reset failure count.
		_, err = t.Exec(`UPDATE subscriptions SET kind = CASE WHEN ? = '' THEN kind ELSE ? END, `+
			`mode = CASE WHEN ? = '' THEN mode ELSE ? END, scope = CASE WHEN ? = '' THEN scope ELSE ? END, `+
			`person = CASE WHEN person = '' THEN ? ELSE person END, `+
			`profile = CASE WHEN profile = '' THEN ? ELSE profile END, author = CASE WHEN ? = '' THEN author ELSE ? END, `+
			`failures = 0 WHERE `+subscriptionKey,
			append([]any{kind, kind, mode, mode, sub.Scope, sub.Scope, sub.Person, sub.Profile, by, by}, sub.key()...)...)
		return err
	})
	return added, err
}

// Unsubscribe deletes a subscription matching its composite key, returning whether a row was removed.
func (s *Store) Unsubscribe(ctx context.Context, task, place, chat, thread string) (bool, error) {
	removed := false
	sub := Subscription{Task: task, Place: strings.TrimSpace(place), Chat: strings.TrimSpace(chat), Thread: strings.TrimSpace(thread)}
	err := s.write(ctx, func(t *tx) error {
		gone, err := t.Exec(`DELETE FROM subscriptions WHERE `+subscriptionKey, sub.key()...)
		if err != nil {
			return err
		}
		n, err := gone.RowsAffected()
		removed = n > 0
		return err
	})
	return removed, err
}

// Subscriptions lists subscriptions filtered by optional task ID and profile list.
func (s *Store) Subscriptions(ctx context.Context, task string, profiles []string) ([]Subscription, error) {
	query := `SELECT ` + subscriptionColumns + ` FROM subscriptions WHERE 1 = 1`
	var args []any
	if task != "" {
		query += " AND task_id = ?"
		args = append(args, task)
	}
	if len(profiles) > 0 {
		query += " AND profile IN (" + marks(len(profiles)) + ")"
		for _, profile := range profiles {
			args = append(args, profile)
		}
	}
	return listed(ctx, s, scanSubscription, query+" ORDER BY task_id, created_at, place, chat, thread", args...)
}

// Take atomically claims unseen events matching kinds for sub, returning nil if another instance claimed them first.
func (s *Store) Take(ctx context.Context, sub Subscription, kinds []string) ([]Event, error) {
	var out []Event
	err := s.write(ctx, func(t *tx) error {
		out = nil
		var seen int64
		err := t.QueryRow(`SELECT seen FROM subscriptions WHERE `+subscriptionKey, sub.key()...).Scan(&seen)
		if errors.Is(err, sql.ErrNoRows) || err == nil && seen != sub.Seen {
			return nil
		}
		if err != nil {
			return err
		}
		query := `SELECT ` + eventColumns + ` FROM task_events e JOIN tasks t ON t.id = e.task_id WHERE e.task_id = ? AND e.id > ?`
		args := []any{sub.Task, seen}
		if len(kinds) > 0 {
			query += " AND e.kind IN (" + marks(len(kinds)) + ")"
			for _, kind := range kinds {
				args = append(args, kind)
			}
		}
		events, err := rowsOf(ctx, t, scanEvent, query+" ORDER BY e.id ASC", args...)
		if err != nil || len(events) == 0 {
			return err
		}
		if _, err := t.Exec(`UPDATE subscriptions SET seen = ? WHERE `+subscriptionKey+` AND seen = ?`,
			append(append([]any{events[len(events)-1].ID}, sub.key()...), seen)...); err != nil {
			return err
		}
		out = events
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Rewind resets the subscription cursor to before a failed delivery and drops the subscription if failures reach limit.
func (s *Store) Rewind(ctx context.Context, sub Subscription, to int64, limit int) (bool, error) {
	dropped := false
	err := s.write(ctx, func(t *tx) error {
		dropped = false
		// Zero or negative limit rewinds without counting a failure (e.g., busy session).
		counted := 0
		if limit > 0 {
			counted = 1
		}
		if _, err := t.Exec(`UPDATE subscriptions SET seen = MIN(seen, ?), failures = failures + ? WHERE `+subscriptionKey,
			append([]any{to, counted}, sub.key()...)...); err != nil {
			return err
		}
		if limit <= 0 {
			return nil
		}
		var failures int
		err := t.QueryRow(`SELECT failures FROM subscriptions WHERE `+subscriptionKey, sub.key()...).Scan(&failures)
		if errors.Is(err, sql.ErrNoRows) || err == nil && failures < limit {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := t.Exec(`DELETE FROM subscriptions WHERE `+subscriptionKey, sub.key()...); err != nil {
			return err
		}
		dropped = true
		return nil
	})
	return dropped, err
}

// Pinged advances the pinged cursor and resets delivery failures.
func (s *Store) Pinged(ctx context.Context, sub Subscription, event int64) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.Exec(`UPDATE subscriptions SET pinged = MAX(pinged, ?), failures = 0 WHERE `+subscriptionKey,
			append([]any{event}, sub.key()...)...)
		return err
	})
}

// Purge deletes subscriptions for done or blocked tasks inactive for longer than age.
func (s *Store) Purge(ctx context.Context, age time.Duration) (int, error) {
	if age <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-age).Unix()
	purged := 0
	err := s.write(ctx, func(t *tx) error {
		gone, err := t.Exec(`DELETE FROM subscriptions WHERE task_id IN (SELECT t.id FROM tasks t WHERE t.status IN (?, ?) AND `+
			`COALESCE((SELECT MAX(e.created_at) FROM task_events e WHERE e.task_id = t.id), t.completed_at, t.created_at) < ?)`,
			Done, Blocked, cutoff)
		if err != nil {
			return err
		}
		n, err := gone.RowsAffected()
		purged = int(n)
		return err
	})
	return purged, err
}

// inherit copies subscriptions from from to to starting at to's latest event.
func (t *tx) inherit(from, to string) error {
	if from == "" || from == to {
		return nil
	}
	_, err := t.Exec(`INSERT OR IGNORE INTO subscriptions (task_id, place, chat, thread, kind, person, scope, profile, mode, `+
		`created_at, seen, author) SELECT ?, place, chat, thread, kind, person, scope, profile, mode, ?, `+
		`(SELECT COALESCE(MAX(id), 0) FROM task_events WHERE task_id = ?), author FROM subscriptions WHERE task_id = ?`, to, t.now.Unix(),
		to, from)
	return err
}
