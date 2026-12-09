package sessions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The adoption arm of a local reservation. Import, Adopt and Restore make sessions with a local surface label and no receipt, which the
// history control binds to the importing owner. The first native resume of such a row reserves a receipt for it through this arm, and
// lineageRoot (lineage_root.go) then checks every later use of that receipt against the adoption binding stored here

// bindAdopted is the adoption arm of a reservation, inside its write: it binds an unrouted row without a receipt, the history of a local
// surface or of an import that kept a local label, to the new receipt, so the native resume continues it as a receipted local session.
// The row keeps its label and its end, gains the route, the chat id, the sender and the origin, and an adoption binding is stored under
// adoptedPrefix. origin is the stored text of the entry's origin
func (s *store) bindAdopted(ctx context.Context, tx *sql.Tx, binding authority.NewBinding, origin string, rule *authority.OwnerRule) error {
	target := binding.Adopted
	if target != binding.Session {
		return fault.Refuse(fault.ReasonStorageUnavailable, "adopted_session_id", "an adopted receipt must carry the id of the row it adopts")
	}
	row, found, err := readClaimRow(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case !found:
		return fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
	case !authority.LocalSource(row.Surface) || row.routed() || row.Profile != binding.Profile ||
		row.User != "" && !authority.SameOwner(row.User, string(binding.Principal), rule):
		return fault.Refuse(fault.ReasonNotFound, "session_id", "the session is not unrouted local history of this profile and sender")
	}
	saved, bound, err := historyBinding(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case bound && !authority.BindingNames(saved, string(binding.Principal), rule):
		return fault.Refuse(fault.ReasonPermissionDenied, "session_id", "the history of this session is bound to another owner")
	}
	step, err := compressionStep(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case step != "":
		return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "a summary continued this session in another")
	}
	if err := s.requireIdle(ctx, tx, target); err != nil {
		return err
	}
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM session_turn_leases WHERE conversation_id = `+leaseKey+` AND expires_at > ?`,
		target, target, now()).Scan(&one); {
	case err == nil:
		return fault.Refuse(fault.ReasonCoordinationRequired, "session_id", "a turn of this session holds its lease")
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	adopted, err := adoptedBound(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case adopted:
		return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "the session was adopted already")
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET session_key = ?, chat_id = ?, user_id = ?, chat_type = 'dm', origin_json = ? WHERE id = ?`,
		binding.Route, binding.Session, string(binding.Principal), origin, target); err != nil {
		return err
	}
	record, err := authority.StoredObject(map[string]any{"session_id": binding.Session, "profile_id": binding.Profile,
		"principal_id": string(binding.Principal), "adopted_session_id": target})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO state_meta (key, value) VALUES (?, ?)`, adoptedPrefix+target, record)
	return err
}

// adoptedBound reports whether an adoption binding is stored under the id, whatever its value holds, so a key with a value that does not
// read still counts as the row's adoption
func adoptedBound(ctx context.Context, q querier, id string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM state_meta WHERE key = ?`, adoptedPrefix+id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
