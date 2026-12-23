package room

import (
	"context"
	"database/sql"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Share represents a locally hosted room mirrored to a peer icebath instance.
type Share struct {
	Room string
	// Profile and Peer identify the local sharing profile and target peer name.
	Profile, Peer string
	// Pushed is the latest event sequence acknowledged by the peer.
	Pushed int64
	// Removing indicates the peer should drop its replica on the next sync before deleting the share.
	Removing bool
	// Error records the last sync error message (empty on success).
	Error string
	// Synced is the last successful sync timestamp; Created is when sharing started.
	Synced, Created time.Time
}

const shareColumns = "room_id, profile, peer, pushed_seq, removing, error, synced_at, created_at"

// scanShare scans one Share row matching shareColumns.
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

// sharesOf queries and scans Share rows in query order.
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

// Share registers or re-enables sharing for a locally hosted room with peer on profile.
func (s *Store) Share(ctx context.Context, binding Binding, profile, peer string) (Share, error) {
	if err := exact(profile, "sharing profile"); err != nil {
		return Share{}, err
	}
	if err := exact(peer, "share peer"); err != nil {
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

// Unshare marks a share for removal on the next sync, returning ErrNoShare if absent.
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

// Shares lists shares for room (or all rooms when empty), ordered by room, profile, and peer.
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

// SharesWith lists all shares targeting peer on profile ordered by room ID.
func (s *Store) SharesWith(ctx context.Context, profile, peer string) ([]Share, error) {
	var out []Share
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = sharesOf(ctx, q, `SELECT `+shareColumns+` FROM shares WHERE profile = ? AND peer = ? ORDER BY room_id`, profile, peer)
		return err
	})
	return out, err
}

// Synced updates sync progress, error state, and timestamp for a share after syncing with peer.
func (s *Store) Synced(ctx context.Context, room, profile, peer string, stored int64, why string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE shares SET pushed_seq = MAX(0, ?), error = ?, synced_at = ? WHERE room_id = ? AND profile = ? `+
			`AND peer = ?`, stored, why, t.stamp(), room, profile, peer)
		return err
	})
}

// Unsynced records a transport-level sync failure message across all shares for peer on profile.
func (s *Store) Unsynced(ctx context.Context, profile, peer, why string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE shares SET error = ? WHERE profile = ? AND peer = ?`, why, profile, peer)
		return err
	})
}

// Unshared deletes a share record after peer confirmation or room disband completion.
func (s *Store) Unshared(ctx context.Context, room, profile, peer string) error {
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM shares WHERE room_id = ? AND profile = ? AND peer = ?`, room, profile, peer)
		return err
	})
}

// Reshare renames a sharing profile across shares and returns the affected row count.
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
