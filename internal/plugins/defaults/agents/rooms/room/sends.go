package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/rs/zerolog/log"
)

// How the delivery of a record of work to an installation that keeps a copy of its room stands
const (
	// SendPending waits for the installation to take the record
	SendPending = "pending"
	// SendAcked is a record the installation took
	SendAcked = "acked"
	// SendRejected is a record the copy of the installation would not keep: of another host or epoch than the copy, following events
	// the copy does not keep, or older than the record the copy keeps
	SendRejected = "rejected"
	// SendReauthorize is a record the installation takes no more over its route until that route is authorized again
	SendReauthorize = "needs_reauthorization"
	// SendInvalidAck is a record the installation answered by taking another record
	SendInvalidAck = "invalid_ack"
	// SendLineage is a record whose hosts the installation can't follow
	SendLineage = "unsupported_lineage"
	// SendInvalid is a record the installation found not valid
	SendInvalid = "invalid_work_evidence"
)

// sendStatuses lists every status a delivery takes, and sendBlocked the statuses of a record the installation refused, which is never
// sent again over the route it was refused on
var (
	sendStatuses = map[string]bool{SendPending: true, SendAcked: true, SendRejected: true, SendReauthorize: true, SendInvalidAck: true,
		SendLineage: true, SendInvalid: true}
	sendBlocked = map[string]bool{SendRejected: true, SendReauthorize: true, SendInvalidAck: true, SendLineage: true, SendInvalid: true}
)

// Stage readies the record of the work of a room this installation hosts for the installation that keeps a copy of it, reached by the
// route given, and reports whether to send it now: once acked, the seq through which the copy keeps the log, covers the event the record
// follows, so the log always reaches a copy before a record of the work it tells. The record staged for an installation is frozen as it
// was staged, and it stays the one sent until the installation takes it, so a room whose work keeps changing still gets a record across.
// A record the installation refused over the route is not sent over that route again, and the room's record now takes its place once it
// says something else. A frozen record whose roster the room no longer has gives way to the room's record now. After the installation
// took a record, the next one staged is the room's record now, and the record it took goes again only over another route, which reaches
// a copy that may not keep it. A disbanded room stages no new record, and the frozen record of it still goes. Staging takes the room's
// work into its record as a capture does. ErrAuthority refuses a room another icebath hosts now, and a refusal of the room's roster or
// log, or of a record past the bounds of the work tables, comes back as it is. A staged or kept record found damaged is set aside, and
// nothing goes to the installation under its host and epoch from then on
func (s *Store) Stage(ctx context.Context, room, installation, route string, acked int64) (Evidence, bool, error) {
	for _, field := range [][2]string{{room, "room id"}, {installation, "copy icebath"}, {route, "copy route"}} {
		if err := exact(field[0], field[1]); err != nil {
			return Evidence{}, false, err
		}
	}
	if acked < 0 {
		return Evidence{}, false, refuse(causeInvalid, "A copy keeps the log through an event seq counted from 0.")
	}
	var staged Evidence
	var send bool
	err := s.write(ctx, func(t *tx) error {
		staged, send = Evidence{}, false
		found, err := wanted(ctx, t, room, true)
		if err != nil {
			return err
		}
		if found.Authority != s.self() {
			return refuse(causeAuthority, "Another icebath hosts the room %s now, so this one sends no record of its work.", room)
		}
		staged, send, err = t.stage(ctx, found, installation, route)
		if errors.Is(err, errDamaged) {
			log.Warn().Str("room", found.ID).Str("installation", installation).Int64("epoch", found.Epoch).
				Msg("A room's work record was damaged, so it was set aside and no record goes to that icebath for the room's epoch")
		}
		if errors.Is(err, errDamaged) || errors.Is(err, errSetAside) {
			// The mark that sets the record aside commits with the write
			staged, send = Evidence{}, false
			return nil
		}
		return err
	})
	if err != nil {
		return Evidence{}, false, err
	}
	return staged, send && staged.Through <= acked, nil
}

// stage is Stage in the write at hand, for a room this installation hosts: the record staged for the installation, and whether it is
// one to send once the copy keeps the log it follows
func (t *tx) stage(ctx context.Context, found Room, installation, route string) (Evidence, bool, error) {
	entry, have, err := scanEntry(t.QueryRowContext(ctx, `SELECT `+sendColumns+` FROM work_sends WHERE room_id = ? AND authority = ? AND `+
		`epoch = ? AND installation = ?`, found.ID, found.Authority, found.Epoch, installation), true)
	if err != nil {
		return Evidence{}, false, err
	}
	var frozen Evidence
	if have {
		if frozen, err = t.kept(ctx, entry); err != nil {
			return Evidence{}, false, err
		}
		// The triggers mark a staged record superseded or historical only once the room moved to another host or epoch
		if entry.disposition != workCurrent {
			return Evidence{}, false, refuse(causeInvalid, "The record of the work of the room %s staged for %s is no longer the current "+
				"one.", found.ID, installation)
		}
	}
	if have && entry.status != SendAcked {
		_, roster, err := seated(found.Members)
		if err != nil {
			return Evidence{}, false, err
		}
		if !(sendBlocked[entry.status] && entry.route == route) && frozen.Roster == hexSum(roster) {
			if entry.route != route || entry.status != SendPending {
				if err := t.restage(ctx, found, installation, route); err != nil {
					return Evidence{}, false, err
				}
			}
			return frozen, true, nil
		}
		if !found.Live() {
			return Evidence{}, false, nil
		}
		record, err := t.present(ctx, found)
		if err != nil {
			return Evidence{}, false, err
		}
		if record.Revision == frozen.Revision && record.Digest == frozen.Digest {
			return Evidence{}, false, nil
		}
		return record, true, t.stageRecord(ctx, record, installation, route)
	}
	if !found.Live() {
		return Evidence{}, false, nil
	}
	record, err := t.present(ctx, found)
	if err != nil {
		return Evidence{}, false, err
	}
	if have && record.Revision == frozen.Revision && record.Digest == frozen.Digest {
		if entry.route == route {
			return Evidence{}, false, nil
		}
		return record, true, t.restage(ctx, found, installation, route)
	}
	return record, true, t.stageRecord(ctx, record, installation, route)
}

// present is the room's record of work now, taken as a capture takes it, in the write at hand
func (t *tx) present(ctx context.Context, found Room) (Evidence, error) {
	spans, err := history(ctx, t, found)
	if err != nil {
		return Evidence{}, err
	}
	return t.record(ctx, found, spans)
}

// restage sends the record staged for the installation again over the route, waiting to be taken
func (t *tx) restage(ctx context.Context, found Room, installation, route string) error {
	_, err := t.ExecContext(ctx, `UPDATE work_sends SET route = ?, status = 'pending' WHERE room_id = ? AND authority = ? AND epoch = ? AND `+
		`installation = ? AND disposition = 'current'`, route, found.ID, found.Authority, found.Epoch, installation)
	return err
}

// stageRecord keeps the record as the one staged for the installation over the route, waiting to be taken, within the bounds of the work
// tables
func (t *tx) stageRecord(ctx context.Context, record Evidence, installation, route string) error {
	encoded, err := json.Marshal(record)
	if err != nil {
		return err
	}
	entry := workEntry{room: record.Room, authority: record.Authority, epoch: record.Epoch, revision: record.Revision, digest: record.Digest,
		record: string(encoded), disposition: workCurrent, sent: true, installation: installation, route: route, status: SendPending}
	if err := t.budget(ctx, entry); err != nil {
		return err
	}
	_, err = t.ExecContext(ctx, `INSERT INTO work_sends (room_id, authority, epoch, installation, route, revision, digest, record, status, `+
		`disposition) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', 'current') ON CONFLICT (room_id, authority, epoch, installation) DO UPDATE `+
		`SET route = excluded.route, revision = excluded.revision, digest = excluded.digest, record = excluded.record, status = `+
		`excluded.status, disposition = excluded.disposition`, entry.room, entry.authority, entry.epoch, entry.installation, entry.route,
		entry.revision, entry.digest, entry.record)
	return err
}

// SendStatus records how the delivery of the record staged for the installation stands, for the route it was staged on, and reports
// whether it did. It does only while the current record staged for the installation under the host and epoch of the record given is that
// very record, over that route, reading back as it was kept. A staged record found damaged is set aside, and the call reports false
func (s *Store) SendStatus(ctx context.Context, room, installation, route string, evidence Evidence, status string) (bool, error) {
	if !sendStatuses[status] {
		return false, refuse(causeInvalid, "A record of work sent to another icebath waits, was taken or was refused, and %s is none of "+
			"those.", strconv.Quote(status))
	}
	for _, field := range [][2]string{{room, "room id"}, {installation, "copy icebath"}, {route, "copy route"}} {
		if err := exact(field[0], field[1]); err != nil {
			return false, err
		}
	}
	want, err := json.Marshal(evidence)
	if err != nil {
		return false, err
	}
	var changed bool
	err = s.write(ctx, func(t *tx) error {
		changed = false
		entry, have, err := scanEntry(t.QueryRowContext(ctx, `SELECT `+sendColumns+` FROM work_sends WHERE room_id = ? AND installation = ? `+
			`AND authority = ? AND epoch = ? AND disposition = 'current'`, room, installation, evidence.Authority, evidence.Epoch), true)
		if err != nil || !have {
			return err
		}
		kept, err := t.kept(ctx, entry)
		if errors.Is(err, errDamaged) {
			log.Warn().Str("room", room).Str("installation", installation).Int64("epoch", evidence.Epoch).
				Msg("A room's work record was damaged, so it was set aside and no record goes to that icebath for the room's epoch")
			return nil
		}
		if err != nil {
			return err
		}
		held, err := json.Marshal(kept)
		if err != nil || string(held) != string(want) {
			return err
		}
		changed, err = one(t.ExecContext(ctx, `UPDATE work_sends SET status = ? WHERE room_id = ? AND installation = ? AND route = ? AND `+
			`revision = ? AND digest = ? AND authority = ? AND epoch = ? AND disposition = 'current'`, status, room, installation, route,
			evidence.Revision, evidence.Digest, evidence.Authority, evidence.Epoch))
		return err
	})
	return changed, err
}

// TakeWork keeps the record of work that the home sent for the room as the record the copy here shows, in place of the one it kept. The
// record must check, be of the host and epoch of the copy, follow no event the copy does not keep yet, and be no older than the record the
// copy keeps. ErrNoRoom refuses a room with no copy from the home, ErrInvalid a record that does not check, ErrAuthority one of another
// host or epoch, and ErrChanged one that follows events the copy does not keep or is older than its record
func (s *Store) TakeWork(ctx context.Context, room, home string, work Evidence) error {
	if err := work.check(room); err != nil {
		return err
	}
	encoded, err := json.Marshal(work)
	if err != nil {
		return err
	}
	return s.write(ctx, func(t *tx) error {
		copied, err := scanReplica(t.QueryRowContext(ctx, `SELECT `+replicaColumns+` FROM replicas WHERE room_id = ?`, room))
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return refuse(causeNoRoom, "This icebath keeps no copy of the room %s.", room)
		case err != nil:
			return err
		case copied.Home != home:
			return refuse(causeNoRoom, "The copy of the room %s here is shared by another icebath.", room)
		case work.Authority != copied.Room.Authority || work.Epoch != copied.Room.Epoch:
			return refuse(causeAuthority, "The work record for the room %s is of %s at epoch %d, but the copy here is of %s at epoch %d.", room,
				work.Authority, work.Epoch, copied.Room.Authority, copied.Room.Epoch)
		case work.Through > copied.Room.Latest:
			return refuse(causeChanged, "The work record for the room %s follows event %d, past event %d that the copy here keeps.", room,
				work.Through, copied.Room.Latest)
		case copied.Work != nil && copied.Work.Authority == work.Authority && copied.Work.Epoch == work.Epoch &&
			work.Revision < copied.Work.Revision:
			return refuse(causeChanged, "The work record for the room %s is revision %d, older than revision %d that the copy here keeps.",
				room, work.Revision, copied.Work.Revision)
		}
		_, err = t.ExecContext(ctx, `UPDATE replicas SET work = ?, updated_at = ? WHERE room_id = ?`, string(encoded), t.stamp(), room)
		return err
	})
}
