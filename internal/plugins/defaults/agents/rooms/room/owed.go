package room

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Owed represents a pending remote seat grant revocation queued for retry until acknowledged or expired.
// Held revocations wait until room disband so active seats remain usable while the room exists.
type Owed struct {
	Room, Member string
	// Digest is the GrantDigest key used for storage and logging.
	Digest string
	// URL is the peer endpoint for revocation, and Grant is the bearer token (redacted by Format).
	URL, Grant string
	// Attempts counts failed delivery attempts.
	Attempts int
	// Expires is when the grant expires; Next is when the next delivery attempt is due.
	Expires, Next time.Time
	// Held indicates this revocation waits until the room is disbanded.
	Held bool
}

// Format formats o while redacting Grant as its SHA-256 digest.
func (o Owed) Format(f fmt.State, verb rune) {
	type fields Owed
	shown := fields(o)
	shown.Grant = shownGrant(o.Grant)
	printHidden(f, verb, "room.Owed", shown)
}

const owedColumns = "room_id, member_id, digest, url, grant_token, attempts, expires_at, next_at, held"

// scanOwed scans one Owed row matching owedColumns.
func scanOwed(row scanner) (Owed, error) {
	var owed Owed
	var expires, next int64
	var held int
	if err := row.Scan(&owed.Room, &owed.Member, &owed.Digest, &owed.URL, &owed.Grant, &owed.Attempts, &expires, &next,
		&held); err != nil {
		return Owed{}, err
	}
	owed.Expires, owed.Next, owed.Held = time.UnixMilli(expires), time.UnixMilli(next), held == 1
	return owed, nil
}

// owedOf queries and scans matching Owed rows in query order.
func owedOf(ctx context.Context, q sqlitex.Querier, query string, args ...any) ([]Owed, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Owed
	for rows.Next() {
		owed, err := scanOwed(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, owed)
	}
	return out, rows.Err()
}

// checkOwed validates room ID, member ID, peer URL, and grant token for a revocation entry.
func checkOwed(room, member, address, grant string) error {
	if err := exact(room, "room id"); err != nil {
		return err
	}
	if err := exact(member, "member id"); err != nil {
		return err
	}
	if _, err := url.Parse(address); err != nil || address == "" || len(address) > 2048 || strings.ContainsAny(address, " \r\n\t") {
		return refuse(causeInvalid, "Grant revocation requires a profile URL without spaces.")
	}
	if grant == "" || len(grant) > maxGrant {
		return refuse(causeInvalid, "Grant revocation requires a grant token up to %d characters.", maxGrant)
	}
	return nil
}

// heldFull returns an ErrFull refusal when held revocations reach the per-member cap,
// preserving existing grants rather than revoking them prematurely.
func heldFull(room, member string) error {
	return refuse(causeFull, "Member %s in room %s has reached the limit of pending replaced grant revocations. Disband the room or wait for an older grant to expire.", member, room)
}

// owe inserts a pending revocation up to owedHorizon, enforcing per-member and global caps.
func (t *tx) owe(ctx context.Context, room, member, address, grant string, expires time.Time, held bool) error {
	now := t.stamp()
	until := min(expires.UnixMilli(), t.now.Add(owedHorizon).UnixMilli())
	digest := GrantDigest(grant)
	var known bool
	if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM owed WHERE room_id = ? AND member_id = ? AND digest = ?)`, room,
		member, digest).Scan(&known); err != nil {
		return err
	}
	if known {
		return nil
	}
	var count int
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM owed WHERE room_id = ? AND member_id = ?`, room, member).Scan(&count); err != nil {
		return err
	}
	if count >= owedPerMember {
		if held {
			return heldFull(room, member)
		}
		return refuse(causeOwedFull, "Member %s in room %s has reached the limit of pending grant revocations. Try again after pending revocations complete.", member,
			room)
	}
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM owed`).Scan(&count); err != nil {
		return err
	}
	if count >= owedTotal {
		// Purge already-expired revocations before failing on the global cap.
		if _, err := t.ExecContext(ctx, `DELETE FROM owed WHERE expires_at <= ?`, now); err != nil {
			return err
		}
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM owed`).Scan(&count); err != nil {
			return err
		}
		if count >= owedTotal {
			return refuse(causeOwedFull, "Pending grant revocations have reached the system limit. Try again after pending revocations complete.")
		}
	}
	_, err := t.ExecContext(ctx, `INSERT INTO owed (room_id, member_id, digest, url, grant_token, expires_at, attempts, next_at, created_at, `+
		`held) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?) ON CONFLICT (room_id, member_id, digest) DO NOTHING`, room, member, digest, address,
		grant, until, now, now, flag(held))
	return err
}

// OweRevoke queues an immediate revocation for grant until expires.
func (s *Store) OweRevoke(ctx context.Context, room, member, address, grant string, expires time.Time) error {
	if err := checkOwed(room, member, address, grant); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		return t.owe(ctx, room, member, address, grant, expires, false)
	})
}

// HoldRevoke holds grant revocation until disband while hosted locally, or queues it immediately otherwise.
func (s *Store) HoldRevoke(ctx context.Context, room, member, address, grant string, expires time.Time) error {
	if err := checkOwed(room, member, address, grant); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		found, err := wanted(ctx, t, room, true)
		if err != nil {
			return err
		}
		// Only hold revocations while the room is live and locally hosted so demoted rooms still revoke immediately.
		held := found.Live() && found.Authority == s.self()
		err = t.owe(ctx, room, member, address, grant, expires, held)
		if held && errors.Is(err, ErrOwedFull) {
			return heldFull(room, member)
		}
		return err
	})
}

// SettleRevoke deletes an owed revocation when retry is zero, or increments attempts and schedules retry.
func (s *Store) SettleRevoke(ctx context.Context, room, member, digest string, retry time.Time) error {
	return s.write(ctx, func(t *tx) error {
		if retry.IsZero() {
			_, err := t.ExecContext(ctx, `DELETE FROM owed WHERE room_id = ? AND member_id = ? AND digest = ?`, room, member, digest)
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE owed SET attempts = attempts + 1, next_at = ? WHERE room_id = ? AND member_id = ? AND digest = ?`,
			retry.UnixMilli(), room, member, digest)
		return err
	})
}

// DueRevokes returns up to limit unheld, unexpired revocations due for delivery, pruning expired entries when present.
func (s *Store) DueRevokes(ctx context.Context, limit int) ([]Owed, error) {
	if limit < 1 || limit > owedTotal {
		return nil, refuse(causeInvalid, "Due revocation limit must be between 1 and %d.", owedTotal)
	}
	now := time.Now().UnixMilli()
	var out []Owed
	var expired bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		if out, err = owedOf(ctx, q, `SELECT `+owedColumns+` FROM owed WHERE held = 0 AND next_at <= ? AND expires_at > ? ORDER BY `+
			`next_at, created_at LIMIT ?`, now, now, limit); err != nil {
			return err
		}
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM owed WHERE expires_at <= ?)`, now).Scan(&expired)
	})
	if err != nil {
		return nil, err
	}
	if expired {
		if err := s.write(ctx, func(t *tx) error {
			_, err := t.ExecContext(ctx, `DELETE FROM owed WHERE expires_at <= ?`, now)
			return err
		}); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// HeldRevokes prunes expired held entries for room and returns remaining valid held revocations in creation order.
func (s *Store) HeldRevokes(ctx context.Context, room string) ([]Owed, error) {
	var out []Owed
	err := s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `DELETE FROM owed WHERE room_id = ? AND held = 1 AND expires_at <= ?`, room, t.stamp()); err != nil {
			return err
		}
		var err error
		out, err = owedOf(ctx, t, `SELECT `+owedColumns+` FROM owed WHERE room_id = ? AND held = 1 AND expires_at > ? ORDER BY created_at, `+
			`member_id, digest`, room, t.stamp())
		return err
	})
	return out, err
}

// OwesRevokes reports whether any pending revocation rows remain in the store.
func (s *Store) OwesRevokes(ctx context.Context) (bool, error) {
	var owes bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM owed)`).Scan(&owes)
	})
	return owes, err
}

// Obligations reports whether room has active remote links or unexpired pending revocations.
func (s *Store) Obligations(ctx context.Context, room string) (bool, error) {
	var bound bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM links WHERE room_id = ?) OR EXISTS (SELECT 1 FROM owed WHERE room_id = ? `+
			`AND expires_at > ?)`, room, room, time.Now().UnixMilli()).Scan(&bound)
	})
	return bound, err
}

// RetireLinks removes all links for room, optionally converting grants to due revocations (owe=true)
// or deleting already-revoked held entries (filtered by revoked digests when non-nil).
func (s *Store) RetireLinks(ctx context.Context, room string, owe bool, revoked []string) (int, error) {
	if err := exact(room, "room id"); err != nil {
		return 0, err
	}
	var gone int
	err := s.write(ctx, func(t *tx) error {
		var err error
		gone, err = t.retireLinks(ctx, room, owe, revoked)
		return err
	})
	return gone, err
}

// retireLinks deletes room links inside tx and either promotes grants to due revocations or clears held entries.
func (t *tx) retireLinks(ctx context.Context, room string, owe bool, revoked []string) (int, error) {
	type seat struct{ member, address, grant string }
	rows, err := t.QueryContext(ctx, `SELECT member_id, url, grant_token FROM links WHERE room_id = ? ORDER BY member_id`, room)
	if err != nil {
		return 0, err
	}
	var seats []seat
	for rows.Next() {
		var each seat
		if err := rows.Scan(&each.member, &each.address, &each.grant); err != nil {
			rows.Close()
			return 0, err
		}
		seats = append(seats, each)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if owe {
		for _, each := range seats {
			if err := t.owe(ctx, room, each.member, each.address, each.grant, HardExpiry(each.grant, t.now), false); err != nil {
				return 0, err
			}
		}
	}
	if _, err := t.ExecContext(ctx, `DELETE FROM links WHERE room_id = ?`, room); err != nil {
		return 0, err
	}
	switch {
	case owe:
		_, err = t.ExecContext(ctx, `UPDATE owed SET held = 0, next_at = ? WHERE room_id = ? AND held = 1`, t.stamp(), room)
	case revoked != nil:
		for _, digest := range revoked {
			if _, err = t.ExecContext(ctx, `DELETE FROM owed WHERE room_id = ? AND held = 1 AND digest = ?`, room, digest); err != nil {
				break
			}
		}
	default:
		_, err = t.ExecContext(ctx, `DELETE FROM owed WHERE room_id = ? AND held = 1`, room)
	}
	if err != nil {
		return 0, err
	}
	return len(seats), nil
}
