package room

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// LinkReady, LinkUnavailable and LinkReauthorize are the possible states for a link to a member on another icebath
const (
	// LinkReady means the member answers at the link address
	LinkReady = "ready"
	// LinkUnavailable means the member icebath was unreachable on the last try, and a later try may reach it
	LinkUnavailable = "unavailable"
	// LinkReauthorize means the member icebath no longer accepts the seat grant, or it changed what the member profile may do. The
	// member gets seated again
	LinkReauthorize = "reauthorize"
)

// LinkTLS and LinkLoopback tell how a link reaches its member: over https, or over http to this computer alone
const (
	LinkTLS      = "tls"
	LinkLoopback = "loopback"
)

// maxGrant caps the characters in the seat grant that a link keeps, maxCatalog caps the bytes in its catalog, and maxLinks caps the
// links that every room keeps together
const (
	maxGrant   = 16 << 10
	maxCatalog = 64 << 10
	maxLinks   = 512
)

// check refuses a remote member location that is not well formed
func (p Peer) check() error {
	if err := exact(p.Installation, "member icebath"); err != nil {
		return err
	}
	if err := exact(p.Profile, "remote member profile"); err != nil {
		return err
	}
	if len(p.URL) > 2048 || strings.ContainsAny(p.URL, " \r\n\t") {
		return refuse(causeInvalid, "A member on another icebath needs its remote profile address, without spaces.")
	}
	if p.Via != "" {
		if err := exact(p.Via, "seating profile"); err != nil {
			return err
		}
	}
	if p.Name != "" {
		if err := exact(p.Name, "member peer"); err != nil {
			return err
		}
	}
	return nil
}

// Link is how this icebath reaches a member on another icebath for the replies in a room this icebath hosts
type Link struct {
	Room, Member string
	// URL is the address where the remote profile takes the room replies
	URL string
	// Profile is the profile at the member icebath that the grant seats, and Scope is the scope of the seat there: the SHA-256 hex
	// digest that the member icebath keeps the runs and files of the seat under, and that a revoke of any grant of the seat revokes
	// whole. Both come from the invitation that seated the member, and each may be empty for a link seated without them
	Profile, Scope string
	// Grant is the seat grant that the member icebath issued. No screen shows it
	Grant string
	// Catalog is the profile catalog in JSON that the member icebath gave when the member was seated
	Catalog string
	// Trace is the id of the route to the member that the logs of its replies carry. The store derives it from the room host, the room
	// and the member the first time it keeps a link for the member, and keeps it from then on, so it never changes with a new grant
	Trace string
	// Security tells how the link reaches the member, LinkTLS or LinkLoopback. The store reads it from the address
	Security string
	Status   string
	// Error gives the reason the member was unreachable on the last try. It is empty after the member answered
	Error   string
	Updated time.Time
}

// Format prints the link as fmt prints its fields, for every verb and flag, with the grant shown by its digest alone, so a log line or an
// error that prints a link never carries the grant
func (l Link) Format(f fmt.State, verb rune) {
	type fields Link
	shown := fields(l)
	shown.Grant = shownGrant(l.Grant)
	printHidden(f, verb, "room.Link", shown)
}

// shownGrant stands for a grant where a link or an owed revoke is printed: the digest of the grant, which the owed revokes are kept and
// logged under, and never the grant itself
func shownGrant(grant string) string {
	if grant == "" {
		return ""
	}
	return "sha256:" + GrantDigest(grant)
}

// printHidden prints the fields of a value whose grant was already hidden, for the verb and the flags of the state, and names it as the
// type given where %#v names its type
func printHidden(f fmt.State, verb rune, typed string, value any) {
	text := fmt.Sprintf(fmt.FormatString(f, verb), value)
	if _, rest, ok := strings.Cut(text, "{"); ok && verb == 'v' && f.Flag('#') {
		text = typed + "{" + rest
	}
	_, _ = io.WriteString(f, text)
}

const linkColumns = "room_id, member_id, url, profile, scope, grant_token, catalog, trace, security, status, error, updated_at"

// scanLink reads the link in a row
func scanLink(row scanner) (Link, error) {
	var link Link
	var updated int64
	if err := row.Scan(&link.Room, &link.Member, &link.URL, &link.Profile, &link.Scope, &link.Grant, &link.Catalog, &link.Trace,
		&link.Security, &link.Status, &link.Error, &updated); err != nil {
		return Link{}, err
	}
	link.Updated = time.UnixMilli(updated)
	return link, nil
}

// linkSecurity returns how a link at the address reaches its member, LinkTLS over https and LinkLoopback over http to this computer,
// and refuses every other address, as a member icebath offers its profiles at no other address
func linkSecurity(address string) (string, error) {
	parsed, err := url.Parse(address)
	switch {
	case err != nil || address == "" || len(address) > 2048 || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || strings.ContainsAny(address, " \r\n\t"):
		return "", refuse(causeInvalid, "A link needs the address of the member's profile, with no spaces, credentials, ? or # part.")
	case parsed.Scheme == "https":
		return LinkTLS, nil
	case parsed.Scheme == "http" && httpx.Loopback(parsed.Hostname()):
		return LinkLoopback, nil
	}
	return "", refuse(causeInvalid, "A link reaches the member over https, or over http on this computer alone.")
}

// linkTrace returns the route id of the member in the room hosted by the authority: trace- and the first 32 hex digits of the SHA-256
// digest of the three, each set apart from the next
func linkTrace(authority, room, member string) string {
	sum := sha256.Sum256([]byte(authority + "\x00" + room + "\x00" + member))
	return "trace-" + hex.EncodeToString(sum[:])[:32]
}

// SaveLink stores the link to a remote member in a live room and replaces the whole link saved before for that member, keeping the
// route id. A new link is refused with ErrFull once maxLinks links are kept, and a link that replaces another is always allowed. A
// replaced grant that serves longer than the new grant is held until the room is disbanded, so the end of the room revokes the seat
// for as long as that grant could pass, and a replacement past the bound for the member's held grants is refused with the link left as
// it was. The held revoke for the new grant is dropped, because the member uses that grant again. Once the link is kept, the rooms file
// and the logs beside it, which hold its grant, are made readable and writable by this user alone, whatever mode they were given since.
// A room this installation no longer hosts is refused with ErrAuthority, so no seat is kept for a room given up to another icebath after
// its seats were taken back
func (s *Store) SaveLink(ctx context.Context, link Link) error {
	if err := exact(link.Room, "room id"); err != nil {
		return err
	}
	if err := exact(link.Member, "member id"); err != nil {
		return err
	}
	security, err := linkSecurity(link.URL)
	if err != nil {
		return err
	}
	switch {
	case link.Grant == "" || len(link.Grant) > maxGrant:
		return refuse(causeInvalid, "A link needs the seat grant, with up to %d characters.", maxGrant)
	case len(link.Catalog) > maxCatalog:
		return refuse(causeInvalid, "The catalog a link keeps takes %d bytes at most.", maxCatalog)
	case link.Scope != "" && checkScope(link.Scope) != nil:
		return refuse(causeInvalid, "The seat scope a link keeps is a SHA-256 digest in lower case hex.")
	}
	if link.Profile != "" {
		if err := exact(link.Profile, "remote member profile"); err != nil {
			return err
		}
	}
	status := strs.Filled(link.Status, LinkReady)
	if status != LinkReady && status != LinkUnavailable && status != LinkReauthorize {
		return refuse(causeInvalid, "A link is ready, unavailable or to be authorized again.")
	}
	err = s.write(ctx, func(t *tx) error {
		found, ok, err := roomOf(ctx, t, link.Room)
		switch {
		case err != nil:
			return err
		case !ok || !found.Live():
			return ErrNoRoom
		case found.Authority != s.self():
			// A room given up to another icebath keeps no new seat here, so the seats Recall takes back as the room goes are all of its seats
			return ErrAuthority
		}
		if member, seated := found.Member(link.Member); !seated || !member.Remote() {
			return refuse(causeInvalid, "The room %s has no member %s from another icebath.", link.Room, link.Member)
		}
		var address, grant, trace string
		err = t.QueryRowContext(ctx, `SELECT url, grant_token, trace FROM links WHERE room_id = ? AND member_id = ?`, link.Room,
			link.Member).Scan(&address, &grant, &trace)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			var kept int
			if err := t.QueryRowContext(ctx, `SELECT COUNT(*) FROM links`).Scan(&kept); err != nil {
				return err
			}
			if kept >= maxLinks {
				return refuse(causeFull, "This computer keeps %d links to room members on other icebaths at most. Disband a room you no "+
					"longer need, then try again.", maxLinks)
			}
		case err != nil:
			return err
		case grant != link.Grant && HardExpiry(grant, t.now).After(HardExpiry(link.Grant, t.now)):
			if err := t.owe(ctx, link.Room, link.Member, address, grant, HardExpiry(grant, t.now), true); err != nil {
				return err
			}
		}
		if trace == "" {
			trace = linkTrace(found.Authority, link.Room, link.Member)
		}
		if _, err := t.ExecContext(ctx, `INSERT INTO links (`+linkColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT `+
			`(room_id, member_id) DO UPDATE SET url = excluded.url, profile = excluded.profile, scope = excluded.scope, grant_token = `+
			`excluded.grant_token, catalog = excluded.catalog, trace = excluded.trace, security = excluded.security, status = `+
			`excluded.status, error = excluded.error, updated_at = excluded.updated_at`, link.Room, link.Member, link.URL, link.Profile,
			link.Scope, link.Grant, link.Catalog, trace, security, status, link.Error, t.stamp()); err != nil {
			return err
		}
		_, err = t.ExecContext(ctx, `DELETE FROM owed WHERE room_id = ? AND member_id = ? AND digest = ? AND held = 1`, link.Room,
			link.Member, GrantDigest(link.Grant))
		return err
	})
	if err != nil {
		return err
	}
	s.ownerOnly()
	return nil
}

// ownerOnly makes the rooms file and the logs SQLite keeps beside it readable and writable by this user alone, as they hold the grants of
// the links. A file that is not there or can't be changed is left as it is. Windows keeps no such mode, and there the files take the access
// list of the folder they are in
func (s *Store) ownerOnly() {
	if runtime.GOOS == "windows" {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Chmod(s.path()+suffix, 0o600)
	}
}

// MarkLink records the link state for the room member and the reason the member was unreachable, and reports whether the member has a
// link. A member without a link stays unchanged, and so does a link that already stands so, its update time included
func (s *Store) MarkLink(ctx context.Context, room, member, status, why string) (bool, error) {
	if status != LinkReady && status != LinkUnavailable && status != LinkReauthorize {
		return false, refuse(causeInvalid, "A link is ready, unavailable or to be authorized again.")
	}
	if status == LinkReady {
		why = ""
	}
	var linked bool
	err := s.write(ctx, func(t *tx) error {
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM links WHERE room_id = ? AND member_id = ?)`, room,
			member).Scan(&linked); err != nil || !linked {
			return err
		}
		_, err := t.ExecContext(ctx, `UPDATE links SET status = ?, error = ?, updated_at = ? WHERE room_id = ? AND member_id = ? AND `+
			`(status != ? OR error != ?)`, status, why, t.stamp(), room, member, status, why)
		return err
	})
	return linked, err
}

// DeleteLinks deletes every link of the room in one write, once the caller revoked their grants, and returns how many it deleted
func (s *Store) DeleteLinks(ctx context.Context, room string) (int, error) {
	var gone int
	err := s.write(ctx, func(t *tx) error {
		changed, err := t.ExecContext(ctx, `DELETE FROM links WHERE room_id = ?`, room)
		if err != nil {
			return err
		}
		n, err := changed.RowsAffected()
		gone = int(n)
		return err
	})
	return gone, err
}

// ProbeGuest reports whether a profile of this computer holds a live seat reservation in the room of another icebath, not run out and
// not revoked, without creating the rooms file, reshaping it or waiting on a writer. A missing file or a file without the reservations
// table gets false, and ErrProbe reports any other failure to read it
func (s *Store) ProbeGuest(ctx context.Context, room, profile string) (bool, error) {
	return s.probe(ctx, "guests", "Room seat reservations can't be checked right now. Try again in a moment.",
		`SELECT EXISTS (SELECT 1 FROM guests WHERE room_id = ? AND profile = ? AND expires_at > ? AND revoked_at IS NULL)`, room, profile,
		time.Now().UnixMilli())
}

// Link returns the link to the room member, or false when the member has no link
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

// Links returns the room links, ordered by member id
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

// Through returns the names for the live rooms that this installation hosts with a member seated through the named peer in the
// profile, sorted by name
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

// Receipt records the run that a member on another icebath started for one try at a room reply, so this icebath can find that run
// again
type Receipt struct {
	Room, Task string
	Generation int64
	Member     string
	// Authority and Epoch identify the room host and epoch when the reply was sent
	Authority string
	Epoch     int64
	// Installation and Profile identify the member icebath and profile that run the reply, Run identifies the run there, and Session
	// the session there that the run answers in, empty while this icebath was not told it
	Installation, Profile, Run, Session string
	// Created is when the receipt was first kept, and Updated when the same run was last reported for the try
	Created, Updated time.Time
}

const receiptColumns = "room_id, task_id, generation, member_id, authority, epoch, installation, profile, run_id, session, created_at, " +
	"updated_at"

// scanReceipt reads the receipt in a row
func scanReceipt(row scanner) (Receipt, error) {
	var receipt Receipt
	var created, updated int64
	if err := row.Scan(&receipt.Room, &receipt.Task, &receipt.Generation, &receipt.Member, &receipt.Authority, &receipt.Epoch,
		&receipt.Installation, &receipt.Profile, &receipt.Run, &receipt.Session, &created, &updated); err != nil {
		return Receipt{}, err
	}
	receipt.Created, receipt.Updated = time.UnixMilli(created), time.UnixMilli(updated)
	return receipt, nil
}

// same reports whether the receipt names the same run of the same member, host and epoch as the other, in the same session
func (r Receipt) same(other Receipt) bool {
	return r.Member == other.Member && r.Authority == other.Authority && r.Epoch == other.Epoch && r.Installation == other.Installation &&
		r.Profile == other.Profile && r.Run == other.Run && r.Session == other.Session
}

// SaveReceipt keeps the receipt for one try at a task and returns the receipt stored for that try. A try has one receipt: a second
// answer with the same run in the same session only moves its update time, and one with another run, session, member, host or epoch is
// refused with ErrTaskTaken and changes nothing. A new receipt also updates the room work record, which lists the remote runs. A receipt
// belongs to a room the store keeps, live or disbanded: ErrNoRoom refuses one for a room the store has no row for, and ErrExpired one for
// a room whose log was removed
func (s *Store) SaveReceipt(ctx context.Context, receipt Receipt) (Receipt, error) {
	for _, field := range [][2]string{{receipt.Room, "room id"}, {receipt.Task, "task id"}, {receipt.Member, "member id"},
		{receipt.Authority, "host icebath"}, {receipt.Installation, "member icebath"},
		{receipt.Profile, "remote member profile"}, {receipt.Run, "run id"}} {
		if err := exact(field[0], field[1]); err != nil {
			return Receipt{}, err
		}
	}
	if receipt.Session != "" {
		if err := exact(receipt.Session, "member session"); err != nil {
			return Receipt{}, err
		}
	}
	if receipt.Generation < 1 || receipt.Epoch < 1 {
		return Receipt{}, refuse(causeInvalid, "A receipt needs its reply's try and its room's epoch, each starting at 1.")
	}
	var kept Receipt
	err := s.write(ctx, func(t *tx) error {
		if _, err := wanted(ctx, t, receipt.Room, true); err != nil {
			return err
		}
		existing, err := scanReceipt(t.QueryRowContext(ctx, `SELECT `+receiptColumns+` FROM receipts WHERE room_id = ? AND task_id = ? AND `+
			`generation = ?`, receipt.Room, receipt.Task, receipt.Generation))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := t.ExecContext(ctx, `INSERT INTO receipts (`+receiptColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				receipt.Room, receipt.Task, receipt.Generation, receipt.Member, receipt.Authority, receipt.Epoch, receipt.Installation,
				receipt.Profile, receipt.Run, receipt.Session, t.stamp(), t.stamp()); err != nil {
				return err
			}
			kept = receipt
			kept.Created, kept.Updated = time.UnixMilli(t.stamp()), time.UnixMilli(t.stamp())
			return t.capture(ctx, receipt.Room)
		case err != nil:
			return err
		case !existing.same(receipt):
			return refuse(causeTaskTaken, "The try %d of the reply %s already has a receipt for the run %s, so the receipt for the run %s "+
				"was not kept.", receipt.Generation, receipt.Task, existing.Run, receipt.Run)
		}
		if _, err := t.ExecContext(ctx, `UPDATE receipts SET updated_at = ? WHERE room_id = ? AND task_id = ? AND generation = ?`, t.stamp(),
			receipt.Room, receipt.Task, receipt.Generation); err != nil {
			return err
		}
		kept = existing
		kept.Updated = time.UnixMilli(t.stamp())
		return nil
	})
	if err != nil {
		return Receipt{}, err
	}
	return kept, nil
}

// DropReceipt deletes the receipt for the try of the receipt given while it still names the run of that receipt, of the same member, host
// and epoch, at the same member icebath and profile, as the member icebath answered it holds no such run, so the try reads as one with no
// run there. A dropped receipt also updates the room work record. It reports whether the receipt went
func (s *Store) DropReceipt(ctx context.Context, receipt Receipt) (bool, error) {
	var dropped bool
	err := s.write(ctx, func(t *tx) error {
		var err error
		if dropped, err = one(t.ExecContext(ctx, `DELETE FROM receipts WHERE room_id = ? AND task_id = ? AND generation = ? AND member_id = ? `+
			`AND authority = ? AND epoch = ? AND installation = ? AND profile = ? AND run_id = ?`, receipt.Room, receipt.Task,
			receipt.Generation, receipt.Member, receipt.Authority, receipt.Epoch, receipt.Installation, receipt.Profile,
			receipt.Run)); err != nil || !dropped {
			return err
		}
		return t.capture(ctx, receipt.Room)
	})
	return dropped, err
}

// Receipt returns the receipt for one try at a task, or false when the try has no receipt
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

// Receipts returns the room receipts for replies that are not over, or with an outcome missing from the log, oldest first
func (s *Store) Receipts(ctx context.Context, room string) ([]Receipt, error) {
	var out []Receipt
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = openReceipts(ctx, q, room, true, 0)
		return err
	})
	return out, err
}

// openReceipts reads through the querier the room receipts of tries whose reply has no outcome in the log, oldest first: a reply not
// over, one over whose outcome the log does not tell yet, and one the file no longer keeps, whose run elsewhere is still known only by
// its receipt. Without published the file keeps no table of what the log published, and every receipt of the room is read. A limit
// above 0 caps how many are read
func openReceipts(ctx context.Context, q sqlitex.Querier, room string, published bool, limit int) ([]Receipt, error) {
	query := `SELECT ` + receiptColumns + ` FROM receipts r WHERE r.room_id = ?`
	if published {
		query += ` AND NOT EXISTS (SELECT 1 FROM publications p WHERE p.room_id = r.room_id AND p.task_id = r.task_id AND p.kind IN ` +
			`('turn.settled', 'turn.failed', 'turn.cancelled'))`
	}
	query += ` ORDER BY r.created_at, r.task_id, r.generation`
	args := []any{room}
	if limit > 0 {
		query, args = query+` LIMIT ?`, append(args, limit)
	}
	rows, err := q.QueryContext(ctx, query, args...)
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

// Secret returns the key that signs the seat grants this icebath issues when its profiles join rooms on other icebaths. The store
// makes the key on the first call and keeps it in the rooms file after that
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
		return nil, errors.New("The room grant signing key is damaged in the rooms file. Move the rooms file away to generate a " +
			"new key.")
	}
	s.mu.Lock()
	s.secret = secret
	s.mu.Unlock()
	return secret, nil
}
