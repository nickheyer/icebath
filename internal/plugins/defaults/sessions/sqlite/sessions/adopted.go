package sessions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Adoption arm of local reservations: binds unrouted local/imported session history to a new
// receipt on first native resume, allowing lineageRoot to verify subsequent uses.

// bindAdopted binds an unrouted local session without a receipt to the new route, chat ID,
// principal, and origin, and records an adoption binding under adoptedPrefix.
func (s *store) bindAdopted(ctx context.Context, tx *sql.Tx, binding authority.NewBinding, origin string, rule *authority.OwnerRule) error {
	target := binding.Adopted
	if target != binding.Session {
		return fault.Refuse(fault.ReasonStorageUnavailable, "adopted_session_id", "adopted receipt must specify the adopted session ID")
	}
	row, found, err := readClaimRow(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case !found:
		return fault.Refuse(fault.ReasonNotFound, "session_id", "session not found")
	case !authority.LocalSource(row.Surface) || row.routed() || row.Profile != binding.Profile ||
		row.User != "" && !authority.SameOwner(row.User, string(binding.Principal), rule):
		return fault.Refuse(fault.ReasonNotFound, "session_id", "session is not unrouted local history for this profile and principal")
	}
	saved, bound, err := historyBinding(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case bound && !authority.BindingNames(saved, string(binding.Principal), rule):
		return fault.Refuse(fault.ReasonPermissionDenied, "session_id", "session history is bound to another owner")
	}
	step, err := compressionStep(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case step != "":
		return fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "session was already continued by a summary")
	}
	if err := s.requireIdle(ctx, tx, target); err != nil {
		return err
	}
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM session_turn_leases WHERE conversation_id = `+leaseKey+` AND expires_at > ?`,
		target, target, now()).Scan(&one); {
	case err == nil:
		return fault.Refuse(fault.ReasonCoordinationRequired, "session_id", "session has an active turn lease")
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	adopted, err := adoptedBound(ctx, tx, target)
	switch {
	case err != nil:
		return err
	case adopted:
		return fault.Refuse(fault.ReasonStorageUnavailable, "session_id", "session was already adopted")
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

// adoptedBound reports whether state_meta contains an adoption key for id regardless of value validity.
func adoptedBound(ctx context.Context, q querier, id string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM state_meta WHERE key = ?`, adoptedPrefix+id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
