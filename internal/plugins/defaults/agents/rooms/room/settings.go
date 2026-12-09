package room

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// RoutingEveryone, RoutingLead and RoutingAuto are the routing modes: a user message reaches every member, the lead member only, or the
// members that a router call picks
const (
	RoutingEveryone = "everyone"
	RoutingLead     = "lead"
	RoutingAuto     = "auto"
)

// MaxPurpose caps the characters in a room purpose, and MaxNotes caps the bytes in the room notes
const (
	MaxPurpose = 500
	MaxNotes   = 4 << 10
)

// pyFields splits the text at every run of the characters Python's str.split counts as whitespace, the ones jsonx.PyStrip trims
func pyFields(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return jsonx.PyStrip(string(r)) == "" })
}

// settle normalizes and checks one settings record: the purpose with its spaces collapsed, the notes trimmed, and a routing mode, with
// the whitespace Python's str.split and str.strip know, as upstream's validate_context. Lead routing needs a lead member id, and every
// other routing mode drops the lead. Purpose and notes may be empty, which clears them
func settle(purpose, notes, routing, lead string) (Settings, error) {
	if !utf8.ValidString(purpose) || !utf8.ValidString(notes) || !utf8.ValidString(routing) || !utf8.ValidString(lead) {
		return Settings{}, refuse(causeInvalid, "Room settings are text.")
	}
	purpose = strings.Join(pyFields(purpose), " ")
	notes = jsonx.PyStrip(notes)
	switch {
	case utf8.RuneCountInString(purpose) > MaxPurpose:
		return Settings{}, refuse(causeInvalid, "A room purpose has %d characters at most.", MaxPurpose)
	case len(notes) > MaxNotes:
		return Settings{}, refuse(causeInvalid, "Room notes take %d bytes at most.", MaxNotes)
	case routing != RoutingEveryone && routing != RoutingLead && routing != RoutingAuto:
		return Settings{}, refuse(causeInvalid, "A room routes messages to everyone, to its lead, or automatically.")
	case routing != RoutingLead:
		return Settings{Purpose: purpose, Notes: notes, Routing: routing}, nil
	case jsonx.PyStrip(lead) == "":
		return Settings{}, refuse(causeInvalid, "Lead routing needs a lead member.")
	}
	lead, err := ident(lead, "lead member id")
	if err != nil {
		return Settings{}, err
	}
	return Settings{Purpose: purpose, Notes: notes, Routing: routing, Lead: lead}, nil
}

// latestPayload returns the payload in the newest room event with the kind, below the seq before when before is positive. It reads the
// log only, so a room that the store does not hold has no such event
func latestPayload(ctx context.Context, q sqlitex.Querier, room, kind string, before int64) (Payload, bool, error) {
	query, args := `SELECT payload FROM events WHERE room_id = ? AND kind = ?`, []any{room, kind}
	if before > 0 {
		query, args = query+` AND seq < ?`, append(args, before)
	}
	var raw string
	err := q.QueryRowContext(ctx, query+` ORDER BY seq DESC LIMIT 1`, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	payload, err := decode(kind, raw)
	if err != nil {
		return nil, false, err
	}
	return payload, true, nil
}

// settingsOf reads the room settings saved last through the querier. A room that never saved settings gets the default settings: an
// empty purpose and empty notes, with every member reached
func settingsOf(ctx context.Context, q sqlitex.Querier, room string) (Settings, error) {
	payload, ok, err := latestPayload(ctx, q, room, KindSettings, 0)
	if err != nil || !ok {
		return Settings{Routing: RoutingEveryone}, err
	}
	return payload.(Settings), nil
}

// LatestPayload returns the payload in the newest room event with the kind, below the seq before when before is positive. A before of 0
// reads the whole log. It reads the log only, so a room missing from the store gets false
func (s *Store) LatestPayload(ctx context.Context, room, kind string, before int64) (Payload, bool, error) {
	var payload Payload
	var ok bool
	err := s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		payload, ok, err = latestPayload(ctx, q, room, kind, before)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return payload, ok, nil
}

// Settings returns the newest room settings, or the default settings when the room never saved any
func (s *Store) Settings(ctx context.Context, room string) (Settings, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return Settings{}, err
	}
	var saved Settings
	err = s.read(ctx, func(q sqlitex.Querier) error {
		var err error
		saved, err = settingsOf(ctx, q, room)
		return err
	})
	return saved, err
}

// SaveSettings writes the room settings as one room.context_set event by the room itself, under the event id, and resolves inside the
// same write whatever the save leaves out. A nil routing or lead takes its value from the settings event already stored under the
// event id when the save is a retry, then from the newest settings event, then from the default settings. The resolved record is
// normalized and checked. A first save with lead routing needs a lead that is both in seated and on the stored roster. A retry returns
// the event stored first and true while the resolved record matches it, and ErrEventTaken otherwise, also after the room was disbanded.
// It returns the resolved record and the event, and refuses ErrNoRoom, ErrExpired, ErrAuthority and ErrFull the way Append does
func (s *Store) SaveSettings(ctx context.Context, binding Binding, event, purpose, notes string, routing, lead *string,
	seated []string) (Settings, Event, bool, error) {
	room, err := ident(binding.Room, "room id")
	if err != nil {
		return Settings{}, Event{}, false, err
	}
	if event, err = ident(event, "event id"); err != nil {
		return Settings{}, Event{}, false, err
	}
	if binding.Epoch < 1 {
		return Settings{}, Event{}, false, refuse(causeInvalid, "Room settings need the room's host epoch, starting at 1.")
	}
	if err := exact(binding.Authority, "host icebath id"); err != nil {
		return Settings{}, Event{}, false, err
	}
	binding.Room = room
	var saved Settings
	var written Event
	var replayed bool
	err = s.write(ctx, func(t *tx) error {
		saved, written, replayed = Settings{}, Event{}, false
		first, retried, err := eventOf(ctx, t, room, event)
		if err != nil {
			return err
		}
		current, original := first.Payload.(Settings)
		if !retried || !original {
			if current, err = settingsOf(ctx, t, room); err != nil {
				return err
			}
		}
		mode, leader := current.Routing, current.Lead
		if routing != nil {
			mode = *routing
		}
		if lead != nil {
			leader = *lead
		}
		record, err := settle(purpose, notes, mode, leader)
		if err != nil {
			return err
		}
		if !retried && record.Routing == RoutingLead {
			found, err := wanted(ctx, t, room, true)
			if err != nil {
				return err
			}
			if !slices.Contains(seated, record.Lead) || found.seats(record.Lead) != nil {
				return refuse(causeInvalid, "The lead must be a member of this room.")
			}
		}
		written, replayed, err = t.append(ctx, Draft{Binding: binding, ID: event, Payload: record}, system())
		saved = record
		return err
	})
	if err != nil {
		return Settings{}, Event{}, false, err
	}
	return saved, written, replayed, nil
}

// ClaimRouter takes the one router call claim for the discussion in the room for the owner until the given time, in one write. The
// store inserts a missing claim, takes over a claim that expired, and leaves an unexpired claim with its holder, the owner included.
// It reports whether the owner holds the claim after the write. A claim is liveness state, so it never moves with a room to another
// host
func (s *Store) ClaimRouter(ctx context.Context, room, discussion, owner string, until time.Time) (bool, error) {
	room, err := ident(room, "room id")
	if err != nil {
		return false, err
	}
	if err := exact(discussion, "discussion id"); err != nil {
		return false, err
	}
	if err := exact(owner, "router call owner"); err != nil {
		return false, err
	}
	var claimed bool
	err = s.write(ctx, func(t *tx) error {
		claimed = false
		var holder string
		err := t.QueryRowContext(ctx, `INSERT INTO router_claims (room_id, discussion, owner, expires_at) VALUES (?, ?, ?, ?) ON CONFLICT `+
			`(room_id, discussion) DO UPDATE SET owner = excluded.owner, expires_at = excluded.expires_at WHERE router_claims.expires_at <= ? `+
			`RETURNING owner`, room, discussion, owner, until.UnixMilli(), t.stamp()).Scan(&holder)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claimed = holder == owner
		return nil
	})
	return claimed, err
}

// ReleaseRouter deletes the router call claim for the discussion in the room in one write, only while the owner holds the claim
func (s *Store) ReleaseRouter(ctx context.Context, room, discussion, owner string) error {
	room, err := ident(room, "room id")
	if err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		_, err := t.ExecContext(ctx, `DELETE FROM router_claims WHERE room_id = ? AND discussion = ? AND owner = ?`, room, discussion, owner)
		return err
	})
}
