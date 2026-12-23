package mail

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// maxUnlisted caps the bots taken off the roster that the store remembers, dropping the oldest first.
const maxUnlisted = 256

// Unlisted is a bot that /bots remove took off the roster: its profile, the handle it had, and when it left.
type Unlisted struct {
	Profile, Handle string
	Removed         time.Time
}

// Unlist records that the bot on profile, answering to handle, left the roster, so a later lookup by either name says why no bot
// matches it.
func (s *Store) Unlist(ctx context.Context, profile, handle string) error {
	return s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `INSERT OR REPLACE INTO unlisted (profile, handle, removed_at) VALUES (?, ?, ?)`, profile,
			strings.ToLower(handle), t.stamp()); err != nil {
			return err
		}
		_, err := t.ExecContext(ctx, `DELETE FROM unlisted WHERE profile NOT IN (SELECT profile FROM unlisted ORDER BY removed_at DESC, `+
			`profile LIMIT ?)`, maxUnlisted)
		return err
	})
}

// Relist forgets that the bot on profile left the roster, once the profile is a bot again or is gone.
func (s *Store) Relist(ctx context.Context, profile string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM unlisted WHERE profile = ?`, profile)
		return err
	})
}

// Unlisted returns the bot taken off the roster with name as its handle or profile, ignoring case and a leading "@", and false when the
// store remembers none.
func (s *Store) Unlisted(ctx context.Context, name string) (Unlisted, bool, error) {
	want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(name), "@"))
	var found Unlisted
	var removed int64
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT profile, handle, removed_at FROM unlisted WHERE handle = ? OR lower(profile) = ? `+
			`ORDER BY removed_at DESC LIMIT 1`, want, want).Scan(&found.Profile, &found.Handle, &removed)
	})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Unlisted{}, false, nil
	case err != nil:
		return Unlisted{}, false, err
	}
	found.Removed = time.UnixMilli(removed)
	return found, true, nil
}
