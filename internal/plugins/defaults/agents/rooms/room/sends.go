package room

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strconv"

	"github.com/rs/zerolog/log"
)

// Delivery statuses for work evidence sent to a replica installation.
const (
	// SendPending indicates evidence awaiting acknowledgment from the replica installation.
	SendPending = "pending"
	// SendAcked indicates the replica installation acknowledged the evidence.
	SendAcked = "acked"
	// SendRejected indicates the replica rejected the evidence due to mismatched host, epoch, sequence, or revision.
	SendRejected = "rejected"
	// SendReauthorize indicates the delivery route requires reauthorization before sending again.
	SendReauthorize = "needs_reauthorization"
	// SendInvalidAck indicates the replica acknowledged a different evidence revision.
	SendInvalidAck = "invalid_ack"
	// SendLineage indicates the replica does not recognize the evidence lineage.
	SendLineage = "unsupported_lineage"
	// SendInvalid indicates the replica rejected the evidence payload as invalid.
	SendInvalid = "invalid_work_evidence"
)

// sendStatuses enumerates valid delivery status values; sendBlocked marks permanent rejections on a route until evidence changes.
var (
	sendStatuses = map[string]bool{SendPending: true, SendAcked: true, SendRejected: true, SendReauthorize: true, SendInvalidAck: true,
		SendLineage: true, SendInvalid: true}
	sendBlocked = map[string]bool{SendRejected: true, SendReauthorize: true, SendInvalidAck: true, SendLineage: true, SendInvalid: true}
)

// Stage prepares work evidence for delivery to installation over route once the replica's acked sequence covers the evidence anchor. Staged evidence stays frozen until acknowledged, blocked on route with a newer local revision, invalidated by a roster change, or superseded by host transfer.
func (s *Store) Stage(ctx context.Context, room, installation, route string, acked int64) (Evidence, bool, error) {
	for _, field := range [][2]string{{room, "room id"}, {installation, "copy icebath"}, {route, "copy route"}} {
		if err := exact(field[0], field[1]); err != nil {
			return Evidence{}, false, err
		}
	}
	if acked < 0 {
		return Evidence{}, false, refuse(causeInvalid, "Replica acknowledged sequence must be non-negative.")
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
			return refuse(causeAuthority, "Room %s is currently hosted by another icebath; refusing to stage work evidence.", room)
		}
		staged, send, err = t.stage(ctx, found, installation, route)
		if errors.Is(err, errDamaged) {
			log.Warn().Str("room", found.ID).Str("installation", installation).Int64("epoch", found.Epoch).
				Msg("Staged room work record is damaged; marking it invalid and suppressing delivery for this epoch")
		}
		if errors.Is(err, errDamaged) || errors.Is(err, errSetAside) {
			// Commit the invalid-disposition mark while returning send=false.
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

// stage selects or refreshes the evidence row staged for installation over route within an active write transaction.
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
		// Database triggers mark rows superseded or historical only on host/epoch changes.
		if entry.disposition != workCurrent {
			return Evidence{}, false, refuse(causeInvalid, "Staged work record for room %s and installation %s is no longer current.",
				found.ID, installation)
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

// present captures the room's current evidence snapshot within t.
func (t *tx) present(ctx context.Context, found Room) (Evidence, error) {
	spans, err := history(ctx, t, found)
	if err != nil {
		return Evidence{}, err
	}
	return t.record(ctx, found, spans)
}

// restage resets the staged send status to pending on the given route.
func (t *tx) restage(ctx context.Context, found Room, installation, route string) error {
	_, err := t.ExecContext(ctx, `UPDATE work_sends SET route = ?, status = 'pending' WHERE room_id = ? AND authority = ? AND epoch = ? AND `+
		`installation = ? AND disposition = 'current'`, route, found.ID, found.Authority, found.Epoch, installation)
	return err
}

// stageRecord upserts record as pending delivery for installation over route after verifying storage quotas.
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

// SendStatus updates the delivery status of staged evidence if the current row still matches evidence, route, authority, and epoch. Corrupted staged rows are quarantined and return false.
func (s *Store) SendStatus(ctx context.Context, room, installation, route string, evidence Evidence, status string) (bool, error) {
	if !sendStatuses[status] {
		return false, refuse(causeInvalid, "Invalid evidence delivery status %s.", strconv.Quote(status))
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
				Msg("Staged room work record is damaged; marking it invalid and suppressing delivery for this epoch")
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

// TakeWork stores incoming evidence sent by home on the matching local replica, validating host/epoch alignment, sequence coverage, and monotonic revision.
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
			return refuse(causeNoRoom, "No replica exists for room %s.", room)
		case err != nil:
			return err
		case copied.Home != home:
			return refuse(causeNoRoom, "Replica for room %s belongs to a different host.", room)
		case work.Authority != copied.Room.Authority || work.Epoch != copied.Room.Epoch:
			return refuse(causeAuthority, "Work record for room %s targets %s at epoch %d, but replica is hosted by %s at epoch %d.", room,
				work.Authority, work.Epoch, copied.Room.Authority, copied.Room.Epoch)
		case work.Through > copied.Room.Latest:
			return refuse(causeChanged, "Work record for room %s references event %d, beyond replica seq %d.", room,
				work.Through, copied.Room.Latest)
		case copied.Work != nil && copied.Work.Authority == work.Authority && copied.Work.Epoch == work.Epoch &&
			work.Revision < copied.Work.Revision:
			return refuse(causeChanged, "Work record for room %s is revision %d, older than stored revision %d.",
				room, work.Revision, copied.Work.Revision)
		}
		_, err = t.ExecContext(ctx, `UPDATE replicas SET work = ?, updated_at = ? WHERE room_id = ?`, string(encoded), t.stamp(), room)
		return err
	})
}
