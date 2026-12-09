package sessions

import (
	"context"
	"database/sql"

	"google.golang.org/protobuf/proto"

	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The carriers of a reply keep what the wire that made it needs to replay it, which the store keeps in the payload of the row without
// reading it. A newer reply can make part of what older replies keep dead weight, such as the checkpoints of a provider's own compaction
// of which only the newest is replayed, so the caller that knows the wire sheds it from the older rows (upstream
// _drop_shadowed_checkpoint_rows, run after every insert of a reply that keeps a checkpoint)

func (s *store) ShedCarriers(ctx context.Context, id string, before int64, key string, shed func(carrier []byte) ([]byte, bool)) (int, error) {
	if id == "" || before <= 0 || key == "" || shed == nil {
		return 0, nil
	}
	rewritten := 0
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		rewritten = 0
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id, payload FROM messages WHERE session_id = ? AND active = 1 AND role = 'assistant' AND id < ?
			AND payload IS NOT NULL ORDER BY id`, id, before)
		if err != nil {
			return err
		}
		type held struct {
			row     int64
			payload []byte
		}
		var found []held
		for rows.Next() {
			var h held
			if err := rows.Scan(&h.row, &h.payload); err != nil {
				rows.Close()
				return err
			}
			found = append(found, h)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		for _, h := range found {
			var extra sessionsv1.Message
			if err := proto.Unmarshal(h.payload, &extra); err != nil {
				return err
			}
			carrier := extra.GetCarriers()[key]
			if len(carrier) == 0 {
				continue
			}
			kept, changed := shed(carrier)
			if !changed {
				continue
			}
			if len(kept) == 0 {
				delete(extra.Carriers, key)
			} else {
				extra.Carriers[key] = kept
			}
			// The payload is written as insert writes it, so a payload left with nothing in it is stored as NULL
			payload, err := payloadOf(&extra)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE messages SET payload = ? WHERE id = ?`, payload, h.row); err != nil {
				return err
			}
			rewritten++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if rewritten > 0 {
		s.changed(id)
	}
	return rewritten, nil
}
