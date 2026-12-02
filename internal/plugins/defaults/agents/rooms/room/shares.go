package room

import (
	"context"
	"database/sql"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A room this installation hosts shared with a peer of one of its profiles, which keeps a copy of it its people read and act on
type Share struct {
	Room string
	// Profile whose peer it is shared with, and the name that profile gives the peer
	Profile, Peer string
	// Seq of the newest event the peer said it keeps
	Pushed int64
	// The peer is to drop its copy, after which the share goes
	Removing bool
	// Why the last sync with the peer failed, empty when it went through
	Error string
	// When the peer last took a sync of the room, zero for never
	Synced, Created time.Time
}

const shareColumns = "room_id, profile, peer, pushed_seq, removing, error, synced_at, created_at"

// The share a row holds
func scanShare(row scanner) (Share, error) {
	var share Share
	var removing int
	var synced sql.NullInt64
	var created int64
	if err := row.Scan(&share.Room, &share.Profile, &share.Peer, &share.Pushed, &removing, &share.Error, &synced, &created); err != nil {
		return Share{}, err
	}
	share.Removing, share.Synced, share.Created = removing == 1, moment(synced), time.UnixMilli(created)
	return share, nil
}

// Shares a query gives, in its order
func sharesOf(ctx context.Context, q sqlitex.Querier, query string, args ...any) ([]Share, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Share
	for rows.Next() {
		share, err := scanShare(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, share)
	}
	return out, rows.Err()
}

// Shares the room this installation hosts with the peer of the profile, the share there already when it is; a share being removed is
// kept again
func (s *Store) Share(ctx context.Context, binding Binding, profile, peer string) (Share, error) {
	if err := exact(profile, "profile a room is shared through"); err != nil {
		return Share{}, err
	}
	if err := exact(peer, "peer a room is shared with"); err != nil {
		return Share{}, err
	}
	var kept Share
	err := s.write(ctx, func(t *tx) error {
		if _, err := hosted(ctx, t, binding); err != nil {
			return err
		}
		if binding.Authority != s.self() {
			return ErrAuthority
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO shares (room_id, profile, peer, created_at) VALUES (?, ?, ?, ?) ON CONFLICT `+
			`(room_id, profile, peer) DO UPDATE SET removing = 0, error = ''`, binding.Room, profile, peer, t.stamp()); err != nil {
			return err
		}
		var err error
		kept, err = scanShare(t.QueryRowContext(ctx, `SELECT `+shareColumns+` FROM shares WHERE room_id = ? AND profile = ? AND peer = ?`,
			binding.Room, profile, peer))
		return err
	})
	return kept, err
}

// Stops sharing the room with the peer of the profile: the peer is told to drop its copy at the next sync, and the share goes once it
// did. ErrNoShare for a room not shared with that peer
func (s *Store) Unshare(ctx context.Context, room, profile, peer string) (Share, error) {
	var kept Share
	err := s.write(ctx, func(t *tx) error {
		changed, err := one(t.ExecContext(ctx, `UPDATE shares SET removing = 1 WHERE room_id = ? AND profile = ? AND peer = ?`, room, profile,
			peer))
		if err != nil {
			return err
		}
		if !changed {
			return ErrNoShare
		}
		kept, err = scanShare(t.QueryRowContext(ctx, `SELECT `+shareColumns+` FROM shares WHERE room_id = ? AND profile = ? AND peer = ?`,
			room, profile, peer))
		return err
	})
	return kept, err
}

// The shares of the room, those of every room for an empty id, by room, profile and peer
func (s *Store) Shares(ctx context.Context, room string) ([]Share, error) {
	var out []Share
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = sharesOf(ctx, q, `SELECT `+shareColumns+` FROM shares WHERE room_id = ? OR ? = '' ORDER BY room_id, profile, peer`, room,
			room)
		return err
	})
	return out, err
}

// The shares through the peer of the profile, by room
func (s *Store) SharesWith(ctx context.Context, profile, peer string) ([]Share, error) {
	var out []Share
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = sharesOf(ctx, q, `SELECT `+shareColumns+` FROM shares WHERE profile = ? AND peer = ? ORDER BY room_id`, profile, peer)
		return err
	})
	return out, err
}

// Notes what the peer said of one room of a sync: the seq it keeps of the room, and why it refused the room, empty when it took it. A
// share being removed keeps being removed
func (s *Store) Synced(ctx context.Context, room, profile, peer string, stored int64, why string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE shares SET pushed_seq = MAX(0, ?), error = ?, synced_at = ? WHERE room_id = ? AND profile = ? `+
			`AND peer = ?`, stored, strs.Clip(why, 1000), t.stamp(), room, profile, peer)
		return err
	})
}

// Notes that a sync with the peer of the profile failed as a whole, on every share with it
func (s *Store) Unsynced(ctx context.Context, profile, peer, why string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE shares SET error = ? WHERE profile = ? AND peer = ?`, strs.Clip(why, 1000), profile, peer)
		return err
	})
}

// Lets the share go: the peer dropped its copy, or holds the whole log of a room disbanded since
func (s *Store) Unshared(ctx context.Context, room, profile, peer string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM shares WHERE room_id = ? AND profile = ? AND peer = ?`, room, profile, peer)
		return err
	})
}

// Gives the shares of a renamed profile its new name; how many shares it carries
func (s *Store) Reshare(ctx context.Context, old, renamed string) (int, error) {
	var moved int
	err := s.write(ctx, func(t *tx) error {
		result, err := t.ExecContext(ctx, `UPDATE OR REPLACE shares SET profile = ? WHERE profile = ?`, renamed, old)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		moved = int(n)
		return err
	})
	return moved, err
}
