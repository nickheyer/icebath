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

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// Maximum byte lengths for room owner stamps and transport bindings.
const (
	maxOwner   = 1 << 10
	maxBinding = 64 << 10
)

// probeWait sets the SQLite busy timeout (ms) used by read-only database probes.
const probeWait = "busy_timeout(50)"

// OwnerRule reports whether a stored room owner stamp authorizes subject.
// A nil rule requires an exact string match.
type OwnerRule func(stored, subject string) bool

// owns checks whether stored owner metadata matches actor directly or via rule.
func (r OwnerRule) owns(stored, actor string) bool {
	if stored == actor {
		return true
	}
	return r != nil && stored != "" && r(stored, actor)
}

// OwnerClaim specifies the host epoch, actor identity, and matching rule for room ownership verification.
type OwnerClaim struct {
	Epoch int64
	Actor string
	Rule  OwnerRule
}

// checkOwner validates that actor is non-empty UTF-8 within maxOwner bytes.
func checkOwner(actor string) error {
	if actor == "" || len(actor) > maxOwner || !utf8.ValidString(actor) {
		return refuse(causeInvalid, "Room owner claim requires a non-empty actor up to %d bytes.", maxOwner)
	}
	return nil
}

// fence verifies that self hosts room at epoch if room exists in the store, returning ErrAuthority on mismatch.
func fence(ctx context.Context, q sqlitex.Querier, self, room string, epoch int64) error {
	if epoch < 1 {
		return refuse(causeInvalid, "Room owner verification requires a 1-based host epoch.")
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

// ownerOf returns the stored owner for room, or false if unowned.
func ownerOf(ctx context.Context, q sqlitex.Querier, room string) (string, bool, error) {
	var owner string
	err := q.QueryRowContext(ctx, `SELECT owner FROM owners WHERE room_id = ?`, room).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return owner, err == nil, err
}

// claim enforces room ownership behind the epoch fence, optionally recording an initial owner on room creation.
// Returns ErrOwner if unowned or owned by another actor.
func (t *tx) claim(ctx context.Context, self, room string, owner OwnerClaim, create bool) error {
	if err := fence(ctx, t, self, room, owner.Epoch); err != nil {
		return err
	}
	if create {
		_, ok, err := ownerOf(ctx, t, room)
		if err != nil {
			return err
		}
		if !ok {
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
	}
	return owns(ctx, t, room, owner)
}

// owns checks that the stored owner of room authorizes the claim's actor, returning ErrOwner if the room is unowned or owned by
// another actor. Callers check the epoch fence first.
func owns(ctx context.Context, q sqlitex.Querier, room string, owner OwnerClaim) error {
	stored, ok, err := ownerOf(ctx, q, room)
	if err != nil {
		return err
	}
	if !ok || !owner.Rule.owns(stored, owner.Actor) {
		return ErrOwner
	}
	return nil
}

// ClaimOwner verifies room ownership for actor under rule behind the epoch fence. It only reads, inside one snapshot, so the room
// list and watchers that check every room take no write lock and wake no change feed.
func (s *Store) ClaimOwner(ctx context.Context, epoch int64, room, actor string, rule OwnerRule) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	if err := checkOwner(actor); err != nil {
		return err
	}
	return s.read(ctx, func(q sqlitex.Querier) error {
		if err := fence(ctx, q, s.self(), room, epoch); err != nil {
			return err
		}
		return owns(ctx, q, room, OwnerClaim{Epoch: epoch, Actor: actor, Rule: rule})
	})
}

// Owner returns the stored owner for room, or false if unowned.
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

// Owned returns all owned room IDs sorted lexicographically.
func (s *Store) Owned(ctx context.Context) ([]string, error) {
	var out []string
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		out, err = texts(ctx, q, `SELECT room_id FROM owners ORDER BY room_id`)
		return err
	})
	return out, err
}

// BindTransport records the opaque transport binding for session once behind the room epoch fence.
// Succeeds idempotently for an identical binding and returns ErrOwner if a different binding is stored.
func (s *Store) BindTransport(ctx context.Context, epoch int64, room, session, binding string) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	if session == "" || len(session) > maxOwner || !utf8.ValidString(session) {
		return refuse(causeInvalid, "Transport binding requires a non-empty session ID up to %d bytes.", maxOwner)
	}
	if len(binding) > maxBinding || !utf8.ValidString(binding) {
		return refuse(causeInvalid, "Transport binding must be valid UTF-8 up to %d bytes.", maxBinding)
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

// Transport returns the stored transport binding for session, or false if absent.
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

// ProbeOwner reports whether room has an owner record without creating or modifying the database.
func (s *Store) ProbeOwner(ctx context.Context, room string) (bool, error) {
	return s.probe(ctx, "owners", "Room owners cannot be checked right now. Try again shortly.",
		`SELECT EXISTS (SELECT 1 FROM owners WHERE room_id = ?)`, room)
}

// ProbeRoom reports whether room exists and is live without creating or modifying the database.
func (s *Store) ProbeRoom(ctx context.Context, room string) (bool, error) {
	return s.probe(ctx, "rooms", "Rooms cannot be checked right now. Try again shortly.",
		`SELECT EXISTS (SELECT 1 FROM rooms WHERE id = ? AND disbanded_at IS NULL)`, room)
}

// probe runs a read-only existence check with a 50ms busy timeout, returning false if the file or table does not exist.
func (s *Store) probe(ctx context.Context, table, unavailable, query string, args ...any) (bool, error) {
	path := s.path()
	info, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil:
		log.Debug().Err(err).Str("path", path).Msg("Failed to probe rooms database")
		return false, refuse(causeProbe, "%s", unavailable)
	case !info.Mode().IsRegular():
		return false, nil
	}
	uri, err := sqlitex.URI(path, url.Values{"mode": {"ro"}, "_pragma": {probeWait}}.Encode())
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to probe rooms database")
		return false, refuse(causeProbe, "%s", unavailable)
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		log.Debug().Err(err).Str("path", path).Msg("Failed to probe rooms database")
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
		log.Debug().Err(err).Str("path", path).Msg("Failed to probe rooms database")
		return false, refuse(causeProbe, "%s", unavailable)
	}
	return found, nil
}
