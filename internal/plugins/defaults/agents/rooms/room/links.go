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

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Remote member link health status values.
const (
	// LinkReady indicates the remote member profile is reachable.
	LinkReady = "ready"
	// LinkUnavailable indicates the last request failed due to a transient reachability error.
	LinkUnavailable = "unavailable"
	// LinkReauthorize indicates the remote peer rejected the seat grant or changed permissions.
	LinkReauthorize = "reauthorize"
)

// Transport security classifications for remote member links.
const (
	LinkTLS      = "tls"
	LinkLoopback = "loopback"
)

// Storage caps for seat grants, peer catalogs, and total remote member links.
const (
	maxGrant   = 16 << 10
	maxCatalog = 64 << 10
	maxLinks   = 512
)

// check validates remote member peer coordinates.
func (p Peer) check() error {
	if err := exact(p.Installation, "member icebath"); err != nil {
		return err
	}
	if err := exact(p.Profile, "remote member profile"); err != nil {
		return err
	}
	if len(p.URL) > 2048 || strings.ContainsAny(p.URL, " \r\n\t") {
		return refuse(causeInvalid, "Remote member requires a profile URL without spaces.")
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

// Link stores connection and authorization details for a remote member in a hosted room.
type Link struct {
	Room, Member string
	// URL is the endpoint serving the remote member profile.
	URL string
	// Profile and Scope identify the seated remote profile and its SHA-256 revocation scope digest.
	Profile, Scope string
	// Grant is the bearer token issued by the peer instance (redacted by Format).
	Grant string
	// Catalog is the JSON capability catalog supplied during seating.
	Catalog string
	// Trace is a stable route identifier derived from authority, room, and member.
	Trace string
	// Security is LinkTLS or LinkLoopback, derived from URL.
	Security string
	Status   string
	// Error records the last connection failure message (empty when LinkReady).
	Error   string
	Updated time.Time
}

// Format formats l while redacting the secret grant token as its SHA-256 digest.
func (l Link) Format(f fmt.State, verb rune) {
	type fields Link
	shown := fields(l)
	shown.Grant = shownGrant(l.Grant)
	printHidden(f, verb, "room.Link", shown)
}

// shownGrant formats grant as a redacted "sha256:<digest>" string.
func shownGrant(grant string) string {
	if grant == "" {
		return ""
	}
	return "sha256:" + GrantDigest(grant)
}

// printHidden writes value using f and verb, replacing the anonymous wrapper type with typed for %#v.
func printHidden(f fmt.State, verb rune, typed string, value any) {
	text := fmt.Sprintf(fmt.FormatString(f, verb), value)
	if _, rest, ok := strings.Cut(text, "{"); ok && verb == 'v' && f.Flag('#') {
		text = typed + "{" + rest
	}
	_, _ = io.WriteString(f, text)
}

const linkColumns = "room_id, member_id, url, profile, scope, grant_token, catalog, trace, security, status, error, updated_at"

// scanLink scans one Link row.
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

// linkSecurity validates address and returns LinkTLS for https URLs or LinkLoopback for loopback http URLs.
func linkSecurity(address string) (string, error) {
	parsed, err := url.Parse(address)
	switch {
	case err != nil || address == "" || len(address) > 2048 || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || strings.ContainsAny(address, " \r\n\t"):
		return "", refuse(causeInvalid, "Link URL must be a valid profile address without spaces, credentials, query parameters, or fragments.")
	case parsed.Scheme == "https":
		return LinkTLS, nil
	case parsed.Scheme == "http" && httpx.Loopback(parsed.Hostname()):
		return LinkLoopback, nil
	}
	return "", refuse(causeInvalid, "Link URL must use https or loopback http.")
}

// linkTrace derives a deterministic route trace ID from authority, room, and member.
func linkTrace(authority, room, member string) string {
	sum := sha256.Sum256([]byte(authority + "\x00" + room + "\x00" + member))
	return "trace-" + hex.EncodeToString(sum[:])[:32]
}

// SaveLink upserts the remote link for a seated remote member in a live locally hosted room, preserving its trace ID.
// Replaced longer-lived grants are queued as held revocations until disband; file permissions are restricted to owner-only.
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
		return refuse(causeInvalid, "Link grant must be non-empty up to %d characters.", maxGrant)
	case len(link.Catalog) > maxCatalog:
		return refuse(causeInvalid, "Link catalog cannot exceed %d bytes.", maxCatalog)
	case link.Scope != "" && checkScope(link.Scope) != nil:
		return refuse(causeInvalid, "Link scope must be a lowercase hex SHA-256 digest.")
	}
	if link.Profile != "" {
		if err := exact(link.Profile, "remote member profile"); err != nil {
			return err
		}
	}
	status := strs.Filled(link.Status, LinkReady)
	if status != LinkReady && status != LinkUnavailable && status != LinkReauthorize {
		return refuse(causeInvalid, "Link status must be ready, unavailable, or reauthorize.")
	}
	err = s.write(ctx, func(t *tx) error {
		found, ok, err := roomOf(ctx, t, link.Room)
		switch {
		case err != nil:
			return err
		case !ok || !found.Live():
			return ErrNoRoom
		case found.Authority != s.self():
			// Reject link updates after authority handoff so Recall covers all locally held seats cleanly.
			return ErrAuthority
		}
		if member, seated := found.Member(link.Member); !seated || !member.Remote() {
			return refuse(causeInvalid, "Room %s has no remote member %s.", link.Room, link.Member)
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
				return refuse(causeFull, "Local rooms can store at most %d remote member links. Disband an unused room and try again.", maxLinks)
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

// ownerOnly restricts Unix permissions on the rooms database and SQLite sidecar files to 0600.
func (s *Store) ownerOnly() {
	if runtime.GOOS == "windows" {
		return
	}
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Chmod(s.path()+suffix, 0o600)
	}
}

// MarkLink updates link status and optional error for member, reporting whether a link exists.
func (s *Store) MarkLink(ctx context.Context, room, member, status, why string) (bool, error) {
	if status != LinkReady && status != LinkUnavailable && status != LinkReauthorize {
		return false, refuse(causeInvalid, "Link status must be ready, unavailable, or reauthorize.")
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

// DeleteLinks removes all stored links for room and returns the deleted count.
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

// ProbeGuest checks without creating or blocking on the database whether profile has an active guest reservation in room.
func (s *Store) ProbeGuest(ctx context.Context, room, profile string) (bool, error) {
	return s.probe(ctx, "guests", "Room seat reservations cannot be checked right now. Try again shortly.",
		`SELECT EXISTS (SELECT 1 FROM guests WHERE room_id = ? AND profile = ? AND expires_at > ? AND revoked_at IS NULL)`, room, profile,
		time.Now().UnixMilli())
}

// Link loads the remote member link for member in room, returning false if absent.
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

// Links returns all remote member links for room ordered by member ID.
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

// Through returns names of live hosted rooms containing a remote member connected via peer on profile, sorted by name.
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

// Receipt records the remote run started on a peer icebath instance for a member reply attempt.
type Receipt struct {
	Room, Task string
	Generation int64
	Member     string
	// Authority and Epoch identify the hosting instance and epoch when dispatched.
	Authority string
	Epoch     int64
	// Installation, Profile, Run, and optional Session identify the remote execution.
	Installation, Profile, Run, Session string
	// Created is when first recorded; Updated is when last confirmed.
	Created, Updated time.Time
}

const receiptColumns = "room_id, task_id, generation, member_id, authority, epoch, installation, profile, run_id, session, created_at, " +
	"updated_at"

// scanReceipt scans one Receipt row.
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

// same reports whether two receipts refer to the same member, authority, epoch, peer, run, and session.
func (r Receipt) same(other Receipt) bool {
	return r.Member == other.Member && r.Authority == other.Authority && r.Epoch == other.Epoch && r.Installation == other.Installation &&
		r.Profile == other.Profile && r.Run == other.Run && r.Session == other.Session
}

// SaveReceipt records or refreshes the remote run receipt for a task attempt and captures updated work evidence.
// Returns ErrTaskTaken if a conflicting receipt already exists for that attempt.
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
		return Receipt{}, refuse(causeInvalid, "Receipt requires a 1-based attempt generation and room epoch.")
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
			return refuse(causeTaskTaken, "Attempt %d of task %s already has a receipt for run %s (cannot overwrite with run %s).",
				receipt.Generation, receipt.Task, existing.Run, receipt.Run)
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

// DropReceipt deletes a receipt only if all identifying fields match and refreshes room work evidence.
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

// Receipt loads the stored receipt for a task attempt, returning false if absent.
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

// Receipts returns receipts for tasks without logged terminal outcomes yet, oldest first.
func (s *Store) Receipts(ctx context.Context, room string) ([]Receipt, error) {
	var out []Receipt
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = openReceipts(ctx, q, room, true, 0)
		return err
	})
	return out, err
}

// openReceipts returns receipts for room, optionally excluding tasks with logged outcomes, capped at limit when positive.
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

// Secret returns or generates the persistent HMAC key used to sign outgoing remote seat grants.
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
		return nil, errors.New("Room grant signing key in database is corrupted. Move the database file aside to generate a " +
			"new key.")
	}
	s.mu.Lock()
	s.secret = secret
	s.mu.Unlock()
	return secret, nil
}
