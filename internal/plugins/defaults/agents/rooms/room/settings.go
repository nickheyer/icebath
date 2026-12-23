package room

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// RoutingEveryone, RoutingLead, and RoutingAuto select which members receive unaddressed user messages.
const (
	RoutingEveryone = "everyone"
	RoutingLead     = "lead"
	RoutingAuto     = "auto"
)

// MaxPurpose caps room purpose characters; MaxNotes caps room notes bytes.
const (
	MaxPurpose = 500
	MaxNotes   = 4 << 10
)

// pyFields splits text on Unicode/control whitespace characters matching jsonx.PyStrip.
func pyFields(text string) []string {
	return strings.FieldsFunc(text, func(r rune) bool { return jsonx.PyStrip(string(r)) == "" })
}

// settle normalizes and validates room settings (collapsing purpose whitespace, trimming notes, checking routing/lead).
// Empty purpose or notes clears those fields; lead is dropped unless routing is RoutingLead.
func settle(purpose, notes, routing, lead string) (Settings, error) {
	if !utf8.ValidString(purpose) || !utf8.ValidString(notes) || !utf8.ValidString(routing) || !utf8.ValidString(lead) {
		return Settings{}, refuse(causeInvalid, "Room settings must be valid UTF-8.")
	}
	purpose = strings.Join(pyFields(purpose), " ")
	notes = jsonx.PyStrip(notes)
	switch {
	case utf8.RuneCountInString(purpose) > MaxPurpose:
		return Settings{}, refuse(causeInvalid, "Room purpose cannot exceed %d characters.", MaxPurpose)
	case len(notes) > MaxNotes:
		return Settings{}, refuse(causeInvalid, "Room notes cannot exceed %d bytes.", MaxNotes)
	case routing != RoutingEveryone && routing != RoutingLead && routing != RoutingAuto:
		return Settings{}, refuse(causeInvalid, "Routing mode must be everyone, lead, or auto.")
	case routing != RoutingLead:
		return Settings{Purpose: purpose, Notes: notes, Routing: routing}, nil
	case jsonx.PyStrip(lead) == "":
		return Settings{}, refuse(causeInvalid, "Lead routing requires a lead member.")
	}
	lead, err := ident(lead, "lead member id")
	if err != nil {
		return Settings{}, err
	}
	return Settings{Purpose: purpose, Notes: notes, Routing: routing, Lead: lead}, nil
}

// latestPayload returns the newest event payload of kind before sequence before (if positive).
// Queries only the event log, returning false if the room or event is absent.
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

// settingsOf returns the latest saved Settings for room, or defaults (everyone routing) if unset.
func settingsOf(ctx context.Context, q sqlitex.Querier, room string) (Settings, error) {
	payload, ok, err := latestPayload(ctx, q, room, KindSettings, 0)
	if err != nil || !ok {
		return Settings{Routing: RoutingEveryone}, err
	}
	return payload.(Settings), nil
}

// LatestPayload returns the newest event payload of kind before sequence before (0 searches all events).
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

// Settings returns the current room settings, defaulting to everyone routing if never saved.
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

// SaveSettings writes a room.context_set system event under event, resolving nil routing/lead from prior state.
// Replays return the original event and true when the resolved record matches, or ErrEventTaken otherwise.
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
		return Settings{}, Event{}, false, refuse(causeInvalid, "Room settings require a 1-based host epoch.")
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
				return refuse(causeInvalid, "Lead must be an active member of this room.")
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

// ClaimRouter atomically acquires or extends the router lease for (room, discussion) if unclaimed or expired.
// Returns true if owner owns the claim after the write.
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

// ReleaseRouter deletes the router lease for (room, discussion) if currently held by owner.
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
