package mail

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Field limits for relayed roster rows.
const (
	linkLabelChars = 80
	linkTitleChars = 120
	linkAboutChars = 160
)

// Profile names, handles, and connection IDs a relaying client sends share one shape.
var linked = lazyRegexp(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

// Linkable reports whether s has the shape of a relaying client's connection ID, profile name, or handle.
func Linkable(s string) bool {
	return linked().MatchString(s)
}

// Link is a bot on another connection of a relaying client.
type Link struct {
	// Connection ID and display label assigned by the relaying client.
	Connection, Label string
	// Remote profile name and mention handle.
	Profile, Handle    string
	Title, Description string
	// Liveness reported by the client, or nil when unknown.
	Online *bool
}

// Clean validates and trims a roster row from a relaying client, reporting false for rows that cannot be addressed.
func (l Link) Clean() (Link, bool) {
	l.Profile, l.Connection = strings.TrimSpace(l.Profile), strings.TrimSpace(l.Connection)
	l.Handle = strings.TrimPrefix(strings.TrimSpace(l.Handle), "@")
	if l.Handle == "" {
		l.Handle = HandleOf(l.Profile)
	}
	if shaped := linked(); l.Profile == "" || l.Connection == "" || !shaped.MatchString(l.Profile) || !shaped.MatchString(l.Handle) ||
		!shaped.MatchString(l.Connection) {
		return Link{}, false
	}
	l.Label = strs.Head(strings.TrimSpace(l.Label), linkLabelChars)
	l.Title = strs.Head(strings.TrimSpace(l.Title), linkTitleChars)
	l.Description = strs.Head(strs.Line(l.Description), linkAboutChars)
	return l, true
}

// Sync replaces the relayed roster with rows, dropping invalid and duplicate rows, and returns the number kept.
func (s *Store) Sync(ctx context.Context, rows []Link) (int, error) {
	seen := map[[2]string]bool{}
	var kept []Link
	for _, row := range rows {
		clean, ok := row.Clean()
		key := [2]string{strings.ToLower(clean.Connection), strings.ToLower(clean.Profile)}
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		kept = append(kept, clean)
	}
	err := s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM links`); err != nil {
			return err
		}
		for _, row := range kept {
			online := -1
			if row.Online != nil {
				online = flag(*row.Online)
			}
			if _, err := t.ExecContext(ctx, `INSERT INTO links (connection, profile, handle, label, title, description, online)
				VALUES (?, ?, ?, ?, ?, ?, ?)`, row.Connection, row.Profile, row.Handle, row.Label, row.Title, row.Description, online); err != nil {
				return err
			}
		}
		_, err := t.ExecContext(ctx, `INSERT INTO meta (name, value) VALUES ('links', ?) ON CONFLICT (name) DO UPDATE SET value = excluded.value`,
			strconv.FormatInt(t.stamp(), 10))
		return err
	})
	return len(kept), err
}

// Links returns the relayed roster ordered by connection and profile, and when a client last synced it (zero if never).
func (s *Store) Links(ctx context.Context) ([]Link, time.Time, error) {
	var out []Link
	var at time.Time
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out, at = nil, time.Time{}
		var stamp string
		switch err := q.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'links'`).Scan(&stamp); {
		case err == nil:
			if ms, err := strconv.ParseInt(stamp, 10, 64); err == nil && ms > 0 {
				at = time.UnixMilli(ms)
			}
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		rows, err := q.QueryContext(ctx, `SELECT connection, profile, handle, label, title, description, online FROM links
			ORDER BY connection, profile`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row Link
			var online int
			if err := rows.Scan(&row.Connection, &row.Profile, &row.Handle, &row.Label, &row.Title, &row.Description, &online); err != nil {
				return err
			}
			if online >= 0 {
				yes := online == 1
				row.Online = &yes
			}
			out = append(out, row)
		}
		return rows.Err()
	})
	return out, at, err
}

// Outgoing returns unsettled relayed deliveries, oldest first: those the bot of profile sent, or every one when profile is empty.
func (s *Store) Outgoing(ctx context.Context, profile string) ([]Delivery, error) {
	var out []Delivery
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = gather(q.QueryContext(ctx, `SELECT `+columns+` FROM deliveries WHERE link <> '' AND status IN (?, ?) AND
			(? = '' OR author = ?) ORDER BY created_at, rowid`, Queued, Running, profile, profile))
		return err
	})
	return out, err
}

// Hand marks queued relayed deliveries as claimed by a client and returns the IDs this call claimed.
func (s *Store) Hand(ctx context.Context, ids []string) ([]string, error) {
	var claimed []string
	err := s.write(ctx, func(t *tx) error {
		claimed = claimed[:0]
		for _, id := range ids {
			taken, err := one(t.ExecContext(ctx, `UPDATE deliveries SET status = ?, run = 'link', tries = tries + 1,
				started_at = COALESCE(started_at, ?), updated_at = ? WHERE id = ? AND link <> '' AND status = ?`, Running, t.stamp(), t.stamp(),
				id, Queued))
			if err != nil {
				return err
			}
			if taken {
				claimed = append(claimed, id)
			}
		}
		return nil
	})
	return claimed, err
}

// Outbox counts the relayed deliveries a client has work for.
type Outbox struct {
	// Deliveries waiting for a client to claim them
	Pending int
	// Claimed deliveries still waiting for a reply
	Claimed int
	// Claimed deliveries whose sender asked to stop them
	Stopping int
}

// Relayed counts the relayed deliveries a client has work for: those the bot of profile sent, or every one when profile is empty.
func (s *Store) Relayed(ctx context.Context, profile string) (Outbox, error) {
	var out Outbox
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT COALESCE(SUM(status = ?), 0), COALESCE(SUM(status = ?), 0),
			COALESCE(SUM(status = ? AND stop <> ''), 0) FROM deliveries WHERE link <> '' AND status IN (?, ?) AND (? = '' OR author = ?)`,
			Queued, Running, Running, Queued, Running, profile, profile).Scan(&out.Pending, &out.Claimed, &out.Stopping)
	})
	return out, err
}
