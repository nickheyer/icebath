package room

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"unicode/utf8"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// maxOwner caps the bytes in a room owner stamp, and maxBinding caps the bytes in a transport binding
const (
	maxOwner   = 1 << 10
	maxBinding = 64 << 10
)

// probeWait is how long a probe waits for a writer that holds the rooms file before it gives up
const probeWait = "busy_timeout(50)"

// OwnerRule reports whether a stored owner stamp belongs to the subject. The caller builds it from the authority contract's owner rule,
// so the rooms store reads stored owners the way every other store does. A nil rule accepts only a stored stamp equal to the subject
type OwnerRule func(stored, subject string) bool

// owns reports whether the stored owner stamp belongs to the actor under the rule
func (r OwnerRule) owns(stored, actor string) bool {
	if stored == actor {
		return true
	}
	return r != nil && stored != "" && r(stored, actor)
}

// OwnerClaim is the owner claim that Create runs first in its write: the epoch the caller hosts the room at, the claiming actor, and
// the rule that reads a stored owner
type OwnerClaim struct {
	Epoch int64
	Actor string
	Rule  OwnerRule
}

// checkOwner refuses an empty or oversized owner stamp
func checkOwner(actor string) error {
	if actor == "" || len(actor) > maxOwner || !utf8.ValidString(actor) {
		return refuse(causeInvalid, "A room owner claim needs the claiming owner, in up to %d bytes of text.", maxOwner)
	}
	return nil
}

// fence refuses an owner write or check from a caller that no longer hosts the room at the given epoch: ErrAuthority once another
// icebath hosts the room or the room moved to another epoch. A room missing from the store has no epoch to compare, so the fence lets
// it through
func fence(ctx context.Context, q sqlitex.Querier, self, room string, epoch int64) error {
	if epoch < 1 {
		return refuse(causeInvalid, "A room owner check needs the room's host epoch, starting at 1.")
	}
	found, ok, err := roomOf(ctx, q, room)
	if err != nil || !ok {
		return err
	}
	if found.Authority != self || found.Epoch != epoch {
		return ErrAuthority
	}
	return nil
}

// ownerOf returns the stored room owner, and false when the room has no owner
func ownerOf(ctx context.Context, q sqlitex.Querier, room string) (string, bool, error) {
	var owner string
	err := q.QueryRowContext(ctx, `SELECT owner FROM owners WHERE room_id = ?`, room).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return owner, err == nil, err
}

// claim checks the claim on the room in the current write, after the epoch fence. With create, the actor becomes the owner of a room
// id that has no owner and that the store never held as a live, disbanded or retired room. In every other case the stored owner must
// belong to the actor under the rule, and ErrOwner refuses the claim when the room has no owner or the owner is someone else
func (t *tx) claim(ctx context.Context, self, room string, owner OwnerClaim, create bool) error {
	if err := fence(ctx, t, self, room, owner.Epoch); err != nil {
		return err
	}
	stored, ok, err := ownerOf(ctx, t, room)
	if err != nil {
		return err
	}
	if !ok && create {
		var known bool
		if err := t.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM rooms WHERE id = ?) OR EXISTS (SELECT 1 FROM retired WHERE `+
			`room_id = ?)`, room, room).Scan(&known); err != nil {
			return err
		}
		if !known {
			_, err := t.ExecContext(ctx, `INSERT INTO owners (room_id, owner) VALUES (?, ?)`, room, owner.Actor)
			return err
		}
	}
	if !ok || !owner.Rule.owns(stored, owner.Actor) {
		return ErrOwner
	}
	return nil
}

// ClaimOwner checks in one write that the stored room owner belongs to the actor under the rule, behind the epoch fence, and writes
// nothing. It refuses ErrAuthority from the fence, and ErrOwner when the room has no owner or the owner is someone else
func (s *Store) ClaimOwner(ctx context.Context, epoch int64, room, actor string, rule OwnerRule) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	if err := checkOwner(actor); err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		return t.claim(ctx, s.self(), room, OwnerClaim{Epoch: epoch, Actor: actor, Rule: rule}, false)
	})
}

// Owner returns the stored room owner, and false when the room has no owner
func (s *Store) Owner(ctx context.Context, room string) (string, bool, error) {
	var owner string
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		owner, ok, err = ownerOf(ctx, q, room)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return owner, ok, nil
}

// Owned returns every room id with a stored owner, sorted
func (s *Store) Owned(ctx context.Context) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = texts(ctx, q, `SELECT room_id FROM owners ORDER BY room_id`)
		return err
	})
	return out, err
}

// BindTransport binds the session to its transport in one write, behind the epoch fence on the room that the session serves. The
// binding is text the caller encodes. A session without a binding gets this binding, the same binding again changes nothing, and
// ErrOwner refuses any other binding, compared byte for byte
func (s *Store) BindTransport(ctx context.Context, epoch int64, room, session, binding string) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	if session == "" || len(session) > maxOwner || !utf8.ValidString(session) {
		return refuse(causeInvalid, "A transport binding needs its session id, in up to %d bytes of text.", maxOwner)
	}
	if len(binding) > maxBinding || !utf8.ValidString(binding) {
		return refuse(causeInvalid, "A transport binding is text of up to %d bytes.", maxBinding)
	}
	return s.write(ctx, func(t *tx) error {
		if err := fence(ctx, t, s.self(), room, epoch); err != nil {
			return err
		}
		var stored string
		err := t.QueryRowContext(ctx, `SELECT binding FROM transports WHERE session = ?`, session).Scan(&stored)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = t.ExecContext(ctx, `INSERT INTO transports (session, binding) VALUES (?, ?)`, session, binding)
			return err
		case err != nil:
			return err
		case stored != binding:
			return ErrOwner
		}
		return nil
	})
}

// Transport returns the stored transport binding for the session, and false when the session has no binding
func (s *Store) Transport(ctx context.Context, session string) (string, bool, error) {
	var binding string
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		binding, ok = "", false
		err := q.QueryRowContext(ctx, `SELECT binding FROM transports WHERE session = ?`, session).Scan(&binding)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		ok = err == nil
		return err
	})
	if err != nil {
		return "", false, err
	}
	return binding, ok, nil
}

// ProbeOwner reports whether the rooms file has an owner for the room, without creating the file, reshaping it or waiting on a
// writer. A missing file or a file without the owners table gets false, and ErrProbe reports any other failure to read it
func (s *Store) ProbeOwner(ctx context.Context, room string) (bool, error) {
	return s.probe(ctx, "owners", "Room owners can't be checked right now. Try again in a moment.",
		`SELECT EXISTS (SELECT 1 FROM owners WHERE room_id = ?)`, room)
}

// ProbeRoom reports whether the rooms file has a live room with the id, without creating the file, reshaping it or waiting on a
// writer. A missing file or a file without the rooms table gets false, and ErrProbe reports any other failure to read it
func (s *Store) ProbeRoom(ctx context.Context, room string) (bool, error) {
	return s.probe(ctx, "rooms", "Rooms can't be checked right now. Try again in a moment.",
		`SELECT EXISTS (SELECT 1 FROM rooms WHERE id = ? AND disbanded_at IS NULL)`, room)
}

// probe runs the yes or no query on a read only connection to the rooms file that waits 50 ms at most for a writer. A missing file or
// a missing table gets false, and every other failure gets ErrProbe in the unavailable words
func (s *Store) probe(ctx context.Context, table, unavailable, query string, args ...any) (bool, error) {
	path := s.path()
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		log.Debug().Err(err).Str("path", path).Msg("The rooms file could not be probed")
		return false, refuse(causeProbe, "%s", unavailable)
	case !info.Mode().IsRegular():
		return false, nil
	}
	uri, err := sqlitex.URI(path, url.Values{"mode": {"ro"}, "_pragma": {probeWait}}.Encode())
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The rooms file could not be probed")
		return false, refuse(causeProbe, "%s", unavailable)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("The rooms file could not be probed")
		return false, refuse(causeProbe, "%s", unavailable)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var found bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`, table).Scan(&found)
	if err == nil && found {
		err = db.QueryRowContext(ctx, query, args...).Scan(&found)
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		log.Debug().Err(err).Str("path", path).Msg("The rooms file could not be probed")
		return false, refuse(causeProbe, "%s", unavailable)
	}
	return found, nil
}
