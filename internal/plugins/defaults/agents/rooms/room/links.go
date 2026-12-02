package room

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How a link to a member of another icebath stands
const (
	// The member is reached at it
	LinkReady = "ready"
	// The icebath of the member could not be reached last time, which the next try may change
	LinkUnavailable = "unavailable"
	// The grant of the seat is no longer taken there, or that icebath changed what its profile may do: the member is seated again
	LinkReauthorize = "reauthorize"
)

// Most characters of a grant a link keeps, and of the catalog
const (
	maxGrant   = 16 << 10
	maxCatalog = 64 << 10
)

// Refusal of where a member of another icebath answers from that is not well formed
func (p Peer) check() error {
	if err := exact(p.Installation, "icebath of a member"); err != nil {
		return err
	}
	if err := exact(p.Profile, "profile of a member there"); err != nil {
		return err
	}
	if len(p.URL) > 2048 || strings.ContainsAny(p.URL, " \r\n\t") {
		return refuse(causeInvalid, "A member of another icebath is reached at the address of its profile there, with no space in it.")
	}
	if p.Via != "" {
		if err := exact(p.Via, "profile that seated a member"); err != nil {
			return err
		}
	}
	if p.Name != "" {
		if err := exact(p.Name, "peer of a member"); err != nil {
			return err
		}
	}
	return nil
}

// How this icebath reaches a member of another icebath for the replies of a room it hosts
type Link struct {
	Room, Member string
	// Address the profile there takes the replies of the room at
	URL string
	// Grant the icebath there issued for the seat, which nothing shows
	Grant string
	// Catalog that icebath gave of the profile as it was seated, as its JSON
	Catalog string
	Status  string
	// Why the member was last not reached, empty when it was
	Error   string
	Updated time.Time
}

const linkColumns = "room_id, member_id, url, grant_token, catalog, status, error, updated_at"

// The link a row holds
func scanLink(row scanner) (Link, error) {
	var link Link
	var updated int64
	if err := row.Scan(&link.Room, &link.Member, &link.URL, &link.Grant, &link.Catalog, &link.Status, &link.Error, &updated); err != nil {
		return Link{}, err
	}
	link.Updated = time.UnixMilli(updated)
	return link, nil
}

// Keeps the link to the member of the room, in place of the one before
func (s *Store) SaveLink(ctx context.Context, link Link) error {
	if err := exact(link.Room, "id of a room"); err != nil {
		return err
	}
	if err := exact(link.Member, "id of a member"); err != nil {
		return err
	}
	switch {
	case link.URL == "" || len(link.URL) > 2048:
		return refuse(causeInvalid, "A link names the address of the member's profile.")
	case link.Grant == "" || len(link.Grant) > maxGrant:
		return refuse(causeInvalid, "A link keeps the grant of the seat, of up to %d characters.", maxGrant)
	case len(link.Catalog) > maxCatalog:
		return refuse(causeInvalid, "The catalog a link keeps takes %d bytes at most.", maxCatalog)
	}
	status := strs.Filled(link.Status, LinkReady)
	if status != LinkReady && status != LinkUnavailable && status != LinkReauthorize {
		return refuse(causeInvalid, "A link is ready, unavailable or to be authorized again.")
	}
	return s.write(ctx, func(t *tx) error {
		found, ok, err := roomOf(ctx, t, link.Room)
		switch {
		case err != nil:
			return err
		case !ok || !found.Live():
			return ErrNoRoom
		}
		if member, seated := found.Member(link.Member); !seated || !member.Remote() {
			return refuse(causeInvalid, "The room %s seats no member %s of another icebath.", link.Room, link.Member)
		}
		_, err = t.ExecContext(ctx, `INSERT INTO links (`+linkColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (room_id, member_id) `+
			`DO UPDATE SET url = excluded.url, grant_token = excluded.grant_token, catalog = excluded.catalog, status = excluded.status, `+
			`error = excluded.error, updated_at = excluded.updated_at`, link.Room, link.Member, link.URL, link.Grant, link.Catalog, status,
			strs.Clip(link.Error, 1000), t.stamp())
		return err
	})
}

// Notes how the link to the member stands, and why it was not reached; nothing for a member with no link
func (s *Store) MarkLink(ctx context.Context, room, member, status, why string) error {
	if status != LinkReady && status != LinkUnavailable && status != LinkReauthorize {
		return refuse(causeInvalid, "A link is ready, unavailable or to be authorized again.")
	}
	if status == LinkReady {
		why = ""
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `UPDATE links SET status = ?, error = ?, updated_at = ? WHERE room_id = ? AND member_id = ? AND `+
			`(status != ? OR error != ?)`, status, strs.Clip(why, 1000), t.stamp(), room, member, status, strs.Clip(why, 1000))
		return err
	})
}

// The link to the member of the room, false when it has none
func (s *Store) Link(ctx context.Context, room, member string) (Link, bool, error) {
	var link Link
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		link, err = scanLink(q.QueryRowContext(ctx, `SELECT `+linkColumns+` FROM links WHERE room_id = ? AND member_id = ?`, room, member))
		if errors.Is(err, sql.ErrNoRows) {
			link, ok = Link{}, false
			return nil
		}
		ok = err == nil
		return err
	})
	return link, ok, err
}

// The links of the room, by member
func (s *Store) Links(ctx context.Context, room string) ([]Link, error) {
	var out []Link
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+linkColumns+` FROM links WHERE room_id = ? ORDER BY member_id`, room)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			link, err := scanLink(rows)
			if err != nil {
				return err
			}
			out = append(out, link)
		}
		return rows.Err()
	})
	return out, err
}

// Names of the live rooms this installation hosts that seat a member through the peer of the profile, by name
func (s *Store) Through(ctx context.Context, profile, peer string) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+roomColumns+` FROM rooms WHERE disbanded_at IS NULL AND authority = ? ORDER BY name, id`,
			s.self())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			found, err := scanRoom(rows)
			if err != nil {
				return err
			}
			for _, member := range found.Members {
				if member.Peer != nil && member.Peer.Via == profile && member.Peer.Name == peer {
					out = append(out, found.Name)
					break
				}
			}
		}
		return rows.Err()
	})
	return out, err
}

// A run of a reply of a member of another icebath as the icebath there took it, by which this icebath finds it again
type Receipt struct {
	Room, Task string
	Generation int64
	Member     string
	// Room as it was hosted as the reply was sent
	Authority string
	Epoch     int64
	// Icebath and profile there that run it, and the run it is there
	Installation, Profile, Run string
	Created                    time.Time
}

const receiptColumns = "room_id, task_id, generation, member_id, authority, epoch, installation, profile, run_id, created_at"

// The receipt a row holds
func scanReceipt(row scanner) (Receipt, error) {
	var receipt Receipt
	var created int64
	if err := row.Scan(&receipt.Room, &receipt.Task, &receipt.Generation, &receipt.Member, &receipt.Authority, &receipt.Epoch,
		&receipt.Installation, &receipt.Profile, &receipt.Run, &created); err != nil {
		return Receipt{}, err
	}
	receipt.Created = time.UnixMilli(created)
	return receipt, nil
}

// Keeps the receipt of the try of the task; the one kept first for the try when there is one, which a second answer of the same
// admission names too
func (s *Store) SaveReceipt(ctx context.Context, receipt Receipt) (Receipt, error) {
	for _, field := range [][2]string{{receipt.Room, "id of a room"}, {receipt.Task, "id of a task"}, {receipt.Member, "id of a member"},
		{receipt.Authority, "icebath that hosts a room"}, {receipt.Installation, "icebath of a member"},
		{receipt.Profile, "profile of a member there"}, {receipt.Run, "id of a run"}} {
		if err := exact(field[0], field[1]); err != nil {
			return Receipt{}, err
		}
	}
	if receipt.Generation < 1 || receipt.Epoch < 1 {
		return Receipt{}, refuse(causeInvalid, "A receipt names the try of its reply and the epoch of its room, each from 1.")
	}
	var kept Receipt
	err := s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO receipts (`+receiptColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			receipt.Room, receipt.Task, receipt.Generation, receipt.Member, receipt.Authority, receipt.Epoch, receipt.Installation,
			receipt.Profile, receipt.Run, t.stamp()); err != nil {
			return err
		}
		var err error
		kept, err = scanReceipt(t.QueryRowContext(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE room_id = ? AND task_id = ? AND `+
			`generation = ?`, receipt.Room, receipt.Task, receipt.Generation))
		return err
	})
	return kept, err
}

// The receipt of the try of the task, false when there is none
func (s *Store) Receipt(ctx context.Context, room, task string, generation int64) (Receipt, bool, error) {
	var receipt Receipt
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		receipt, err = scanReceipt(q.QueryRowContext(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE room_id = ? AND task_id = ? AND `+
			`generation = ?`, room, task, generation))
		if errors.Is(err, sql.ErrNoRows) {
			receipt, ok = Receipt{}, false
			return nil
		}
		ok = err == nil
		return err
	})
	return receipt, ok, err
}

// The receipts of the room, of the replies not over or whose outcome is not in the log yet, the oldest first
func (s *Store) Receipts(ctx context.Context, room string) ([]Receipt, error) {
	var out []Receipt
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = openReceipts(ctx, q, room)
		return err
	})
	return out, err
}

// The receipts of the room whose task is not over or whose outcome is not in the log, as the querier reads them
func openReceipts(ctx context.Context, q sqlitex.Querier, room string) ([]Receipt, error) {
	rows, err := q.QueryContext(ctx, `SELECT r.room_id, r.task_id, r.generation, r.member_id, r.authority, r.epoch, r.installation, `+
		`r.profile, r.run_id, r.created_at FROM receipts r JOIN tasks t ON t.room_id = r.room_id AND t.id = r.task_id WHERE r.room_id = ? `+
		`AND (t.status NOT IN ('settled', 'failed', 'cancelled') OR NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = t.room_id `+
		`AND p.task_id = t.id AND p.kind IN ('turn.settled', 'turn.failed', 'turn.cancelled'))) ORDER BY r.created_at, r.task_id, `+
		`r.generation`, room)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Receipt
	for rows.Next() {
		receipt, err := scanReceipt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, receipt)
	}
	return out, rows.Err()
}

// The key this icebath signs the grants of seats in the rooms of other icebaths with, made the first time it is asked for and kept in
// the file of the rooms from then on
func (s *Store) Secret(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	cached := s.secret
	s.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	var kept string
	err := s.write(ctx, func(t *tx) error {
		if _, err := t.ExecContext(ctx, `INSERT OR IGNORE INTO meta (name, value) VALUES ('grants', ?)`, strs.Random(32)); err != nil {
			return err
		}
		return t.QueryRowContext(ctx, `SELECT value FROM meta WHERE name = 'grants'`).Scan(&kept)
	})
	if err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(kept)
	if err != nil || len(secret) < 32 {
		return nil, errors.New("The key the rooms sign grants with is damaged in their file. Move the file of the rooms aside to have a " +
			"new one made.")
	}
	s.mu.Lock()
	s.secret = secret
	s.mu.Unlock()
	return secret, nil
}
