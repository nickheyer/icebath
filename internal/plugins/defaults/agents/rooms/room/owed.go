package room

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Owed is a grant revoke that this icebath owes the icebath of a room member: a grant it was handed for the seat of the member, sent
// back to the address of the member to be revoked there, again and again until it lands or the grant stops serving. A held revoke
// waits for its room to be disbanded, so the seat it revokes stays usable while the room lives
type Owed struct {
	Room, Member string
	// Digest is the GrantDigest of the grant, the key the revoke is kept and logged under
	Digest string
	// URL is the address of the member's profile, where the revoke is sent, and Grant is the grant it revokes. No screen shows it
	URL, Grant string
	// Attempts counts the sends of the revoke that failed so far
	Attempts int
	// Expires is when the grant stops serving, and the revoke is no longer owed after it. Next is when the revoke is due
	Expires, Next time.Time
	// Held reports a revoke that waits for its room to be disbanded
	Held bool
}

// Format prints the owed revoke as fmt prints its fields, for every verb and flag, with the grant shown by its digest alone, so a log line
// or an error that prints an owed revoke never carries the grant
func (o Owed) Format(f fmt.State, verb rune) {
	type fields Owed
	shown := fields(o)
	shown.Grant = shownGrant(o.Grant)
	printHidden(f, verb, "room.Owed", shown)
}

const owedColumns = "room_id, member_id, digest, url, grant_token, attempts, expires_at, next_at, held"

// scanOwed reads the owed revoke in a row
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

// owedOf reads every owed revoke that the query gives, in its order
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

// checkOwed refuses a revoke whose room, member, member address or grant is not well formed
func checkOwed(room, member, address, grant string) error {
	if err := exact(room, "room id"); err != nil {
		return err
	}
	if err := exact(member, "member id"); err != nil {
		return err
	}
	if _, err := url.Parse(address); err != nil || address == "" || len(address) > 2048 || strings.ContainsAny(address, " \r\n\t") {
		return refuse(causeInvalid, "A grant revoke needs the address of the member's profile, without spaces.")
	}
	if grant == "" || len(grant) > maxGrant {
		return refuse(causeInvalid, "A grant revoke needs the grant, with up to %d characters.", maxGrant)
	}
	return nil
}

// heldFull is the refusal of a held revoke past the bound for its member. It counts as ErrFull and never as ErrOwedFull, so a caller
// keeps the grant it could not hold rather than revoking it while its room lives
func heldFull(room, member string) error {
	return refuse(causeFull, "The member %s of the room %s has too many replaced grants waiting to be revoked when the room is disbanded, so "+
		"the new grant was not kept. Disband the room, or try again once an older grant expires.", member, room)
}

// owe records one owed revoke in the write at hand. The revoke is owed until the grant expires, and never past owedHorizon from now.
// A revoke kept before under the same room, member and grant stays as it is. Then the bound for the member applies, and then the
// bound for every member together, where the revokes of grants that expired go first to make room. A held revoke past the bound for
// its member is refused with heldFull, and every other revoke past a bound with ErrOwedFull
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
		return refuse(causeOwedFull, "Too many grant revokes are owed to the member %s of the room %s. Try again once they are sent.", member,
			room)
	}
	if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM owed`).Scan(&count); err != nil {
		return err
	}
	if count >= owedTotal {
		// A grant past its time passes nowhere, so its revoke is the one to give up
		if _, err := t.ExecContext(ctx, `DELETE FROM owed WHERE expires_at <= ?`, now); err != nil {
			return err
		}
		if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM owed`).Scan(&count); err != nil {
			return err
		}
		if count >= owedTotal {
			return refuse(causeOwedFull, "Too many grant revokes are owed to the icebaths of room members. Try again once they are sent.")
		}
	}
	_, err := t.ExecContext(ctx, `INSERT INTO owed (room_id, member_id, digest, url, grant_token, expires_at, attempts, next_at, created_at, `+
		`held) VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?, ?) ON CONFLICT (room_id, member_id, digest) DO NOTHING`, room, member, digest, address,
		grant, until, now, now, flag(held))
	return err
}

// OweRevoke records that this icebath owes the revoke of a grant it was handed for the seat of the member and never kept as the
// member's link, due at once and owed until the grant expires. The room needs no row, so a revoke stays owed after its room is gone. It
// refuses ErrOwedFull when the revokes owed to the member, or to every member together, reach their bound
func (s *Store) OweRevoke(ctx context.Context, room, member, address, grant string, expires time.Time) error {
	if err := checkOwed(room, member, address, grant); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		return t.owe(ctx, room, member, address, grant, expires, false)
	})
}

// HoldRevoke keeps the revoke of a grant handed for the seat of the member until the room is disbanded, while the room lives, so the
// seat stays usable for the room. A disbanded room, and one given up to another icebath, owe the revoke at once instead. It refuses
// ErrNoRoom for a room the store has no row for and ErrExpired for one whose log was removed. Past a bound, a live room hosted here
// refuses with a refusal that counts as ErrFull and never as ErrOwedFull, and any other room with ErrOwedFull
func (s *Store) HoldRevoke(ctx context.Context, room, member, address, grant string, expires time.Time) error {
	if err := checkOwed(room, member, address, grant); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		found, err := wanted(ctx, t, room, true)
		if err != nil {
			return err
		}
		// A revoke waits for the room only while the room lives here: a room given up to another icebath is never disbanded here
		held := found.Live() && found.Authority == s.self()
		err = t.owe(ctx, room, member, address, grant, expires, held)
		if held && errors.Is(err, ErrOwedFull) {
			return heldFull(room, member)
		}
		return err
	})
}

// SettleRevoke forgets the owed revoke once it landed, for a zero retry time, or counts the failed send and makes the revoke due again at
// the retry time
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

// DueRevokes returns up to limit owed revokes that are due now, not held and not expired, the one due first first, and the one recorded
// first among those due at once. The revokes whose grant expired are deleted in a write of their own, only when one is there, so a
// look that finds nothing expired takes no write lock
func (s *Store) DueRevokes(ctx context.Context, limit int) ([]Owed, error) {
	if limit < 1 || limit > owedTotal {
		return nil, refuse(causeInvalid, "A read of the owed grant revokes gives between 1 and %d of them.", owedTotal)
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

// HeldRevokes returns, in one write, the held revokes of the room whose grant still serves, the one held first first, after deleting
// the held revokes of the room whose grant expired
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

// OwesRevokes reports whether this icebath owes any grant revoke, held or not, expired or not
func (s *Store) OwesRevokes(ctx context.Context) (bool, error) {
	var owes bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM owed)`).Scan(&owes)
	})
	return owes, err
}

// Obligations reports whether the room still reaches a member on another icebath: it keeps a link, or a revoke of a grant for its seats
// is owed or held and the grant still serves
func (s *Store) Obligations(ctx context.Context, room string) (bool, error) {
	var bound bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		return q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM links WHERE room_id = ?) OR EXISTS (SELECT 1 FROM owed WHERE room_id = ? `+
			`AND expires_at > ?)`, room, room, time.Now().UnixMilli()).Scan(&bound)
	})
	return bound, err
}

// RetireLinks drops every link of the room in one write and returns how many it dropped. With owe, the grant of each link becomes an
// owed revoke until it expires, under the bounds of OweRevoke, and the held revokes of the room become due at once. Without owe the
// caller revoked every link and held grant itself, so the held revokes of the room are forgotten: only those whose digest is in revoked
// when revoked is not nil, as a grant held while the caller was revoking is revoked by a later pass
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

// retireLinks drops the links of the room in the write at hand as RetireLinks tells, and returns how many it dropped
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
