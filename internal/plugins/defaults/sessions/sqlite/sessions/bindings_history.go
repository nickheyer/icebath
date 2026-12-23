package sessions

import (
	"context"
	"database/sql"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// History control authorizes mutations on unreceipted sessions (imported/restored rows and unrouted local surface history).
// Imports bind sessions on creation; receipted mutations claim unbound sessions on first edit. sameHistoryOwner checks ownership
// across compaction lineages for deletion walks.

// claimRow holds session metadata examined during history ownership checks.
type claimRow struct {
	// Source is the originating surface; Surface is the current surface.
	Source, Surface string
	// User is the owner user ID, or empty when unset.
	User string
	// Profile is the owning profile name.
	Profile string
	// Key, Chat, and Origin are the routing columns, each empty when unset.
	Key, Chat, Origin string
}

// routed reports whether the row has routing metadata (session_key, chat_id, or origin_json).
// Routed rows belong to live native/API transcripts rather than unrouted history.
func (r claimRow) routed() bool {
	return r.Key != "" || r.Chat != "" || r.Origin != ""
}

// history reports whether an unrouted row is eligible for history control (local surface or import origin).
func (r claimRow) history() bool {
	return authority.LocalSource(r.Surface) || r.Surface == importSource || r.Source == importSource
}

// readClaimRow loads claimRow for session, returning false if missing.
func readClaimRow(ctx context.Context, q querier, session string) (claimRow, bool, error) {
	var r claimRow
	err := q.QueryRowContext(ctx, `SELECT source, surface, COALESCE(user_id, ''), profile, COALESCE(session_key, ''), COALESCE(chat_id, ''),
		COALESCE(origin_json, '') FROM sessions WHERE id = ?`, session).Scan(&r.Source, &r.Surface, &r.User, &r.Profile, &r.Key, &r.Chat, &r.Origin)
	if errors.Is(err, sql.ErrNoRows) {
		return claimRow{}, false, nil
	}
	return r, err == nil, err
}

// historyBinding returns the raw history_controls binding string for session, or false if absent.
func historyBinding(ctx context.Context, q querier, session string) (string, bool, error) {
	var binding string
	err := q.QueryRowContext(ctx, `SELECT binding FROM history_controls WHERE session_id = ?`, session).Scan(&binding)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return binding, err == nil, err
}

// importHistoryControl binds newly imported sessions to actor inside the import transaction.
func importHistoryControl(ctx context.Context, tx *sql.Tx, actor authority.HistoryActor, ids []string) error {
	binding := authority.ControlBinding(actor.Profile, actor.Subject)
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO history_controls (session_id, binding) VALUES (?, ?)`, id, binding); err != nil {
			return err
		}
	}
	return nil
}

// authorizeHistory verifies that actor may modify unrouted history for session, returning whether session is history.
// When claim is true, unbound history is recorded under actor in history_controls.
func authorizeHistory(ctx context.Context, q querier, actor authority.HistoryActor, session string, claim bool,
	rule *authority.OwnerRule) (bool, error) {
	row, found, err := readClaimRow(ctx, q, session)
	if err != nil || !found || row.routed() {
		return false, err
	}
	saved, bound, err := historyBinding(ctx, q, session)
	switch {
	case err != nil:
		return false, err
	case bound && !authority.BindingNames(saved, actor.Subject, rule):
		return false, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "session history is bound to another owner")
	case bound:
		return true, nil
	case !row.history():
		return false, nil
	case row.User != "" && !authority.SameOwner(row.User, actor.Subject, rule):
		return false, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "session history belongs to another owner")
	case !actor.MayCreate:
		return false, fault.Refuse(fault.ReasonPermissionDenied, "session_id", "caller lacks permission to claim session history")
	case claim:
		if _, err := q.ExecContext(ctx, `INSERT INTO history_controls (session_id, binding) VALUES (?, ?)`, session,
			authority.ControlBinding(actor.Profile, actor.Subject)); err != nil {
			return false, err
		}
	}
	return true, nil
}

// sameHistoryOwner reports whether member belongs to the same history owner as anchor across a compaction lineage.
// Routed members must match anchor's user_id, session_key, and chat_id exactly; unrouted members must agree on history_controls
// bindings (if any) and owner identity.
func sameHistoryOwner(ctx context.Context, q querier, anchor, member string, rule *authority.OwnerRule) (bool, error) {
	from, found, err := readClaimRow(ctx, q, anchor)
	if err != nil || !found {
		return false, err
	}
	row, found, err := readClaimRow(ctx, q, member)
	if err != nil || !found {
		return false, err
	}
	if row.routed() {
		return sameRoute(ctx, q, anchor, member)
	}
	binding, err := storedBinding(ctx, q, member)
	if err != nil {
		return false, err
	}
	anchored, err := storedBinding(ctx, q, anchor)
	if err != nil {
		return false, err
	}
	switch {
	case !authority.BindingsAgree(binding, anchored, rule):
		return false, nil
	case binding != nil:
		return true, nil
	}
	peer := row.Surface == from.Surface && !from.routed()
	return (row.history() || peer) && (row.User == "" || authority.OwnersAgree(row.User, from.User, rule)), nil
}

// sameRoute reports whether anchor and member have identical user_id, session_key, and chat_id values (with NULL != ”).
func sameRoute(ctx context.Context, q querier, anchor, member string) (bool, error) {
	var same bool
	err := q.QueryRowContext(ctx, `SELECT a.user_id IS m.user_id AND a.session_key IS m.session_key AND a.chat_id IS m.chat_id
		FROM sessions a, sessions m WHERE a.id = ? AND m.id = ?`, anchor, member).Scan(&same)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return same, err
}

// storedBinding returns a pointer to session's history_controls binding, or nil when unbound.
func storedBinding(ctx context.Context, q querier, session string) (*string, error) {
	binding, bound, err := historyBinding(ctx, q, session)
	if err != nil || !bound {
		return nil, err
	}
	return &binding, nil
}

// requireHistoryClaim verifies ownership or native-transport presence before claiming unbound unrouted history.
func requireHistoryClaim(ctx context.Context, q querier, actor authority.HistoryActor, session string, native bool,
	rule *authority.OwnerRule) error {
	row, found, err := readClaimRow(ctx, q, session)
	if err != nil || !found || row.routed() {
		return err
	}
	_, bound, err := historyBinding(ctx, q, session)
	switch {
	case err != nil || bound:
		return err
	case row.Profile == actor.Profile && row.User != "" && authority.SameOwner(row.User, actor.Subject, rule):
		return nil
	case !native:
		return fault.Refuse(fault.ReasonPermissionDenied, "session_id",
			"only the history owner or native transport client may access this session")
	}
	return nil
}

// AuthorizeHistory checks read-only history authorization, running requireHistoryClaim first when Native is set.
func (b bindings) AuthorizeHistory(ctx context.Context, check authority.HistoryCheck, owner *authority.OwnerRule) (bool, error) {
	actor := authority.NewHistoryActor(check.Profile, check.Subject, check.MayCreate)
	db, done, err := b.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	if check.Native != nil {
		if err := requireHistoryClaim(ctx, db, actor, check.Session, *check.Native, owner); err != nil {
			return false, typed(err, check.Session)
		}
	}
	allowed, err := authorizeHistory(ctx, db, actor, check.Session, false, owner)
	return allowed, typed(err, check.Session)
}

// HistoryBinding returns the raw history_controls binding string for session, or false if unbound.
func (b bindings) HistoryBinding(ctx context.Context, session string) (string, bool, error) {
	db, done, err := b.s.read(ctx)
	if err != nil {
		return "", false, err
	}
	defer done()
	return historyBinding(ctx, db, session)
}
