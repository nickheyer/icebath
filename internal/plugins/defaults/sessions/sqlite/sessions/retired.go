package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// The reads below are the read side of the deletion fence. A delete marks every id it removes in retired_sessions, so no create,
// admission or route uses the id again: the marker of a user's delete stays for good, and the marker of a housekeeping sweep ages out
// at the retry horizon. A marker past the horizon fences nothing from the moment it ages out, also before the tombstone reaper deletes it,
// so every reader here and the reaper agree on which ids are retired

// fenceHorizon returns the time before which a sweep's marker has aged out: the retry horizon before now
func fenceHorizon() float64 {
	return now() - authority.RetryHorizon.Seconds()
}

// retiredIn reports whether the session id carries a live retirement marker: the marker of a user's delete, which never ages out, or
// the marker of a sweep that is younger than the retry horizon
func retiredIn(ctx context.Context, q querier, id string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM retired_sessions WHERE session_id = ? AND (expires = 0 OR retired_at > ?)`, id,
		fenceHorizon()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// createConflict returns the refusal of a create that names the session id itself, and nil when the id is free: a *fault.Conflict on
// the session when a session with the id exists, and a *fault.Retired when a delete retired the id. A session made again beside its
// marker would list fine and then refuse every turn, so a retired id is never created again. The create runs it in its own write, so a
// racing create of the same id sees the row
func createConflict(ctx context.Context, q querier, id string) error {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, id).Scan(&one)
	switch {
	case err == nil:
		return &fault.Conflict{Entity: "session", ID: id, Text: "A session with the id " + id + " already exists, so no session was created."}
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	retired, err := retiredIn(ctx, q, id)
	if err != nil {
		return err
	}
	if retired {
		return &fault.Retired{Session: id}
	}
	return nil
}

// keepPassedFences makes the markers that a walk of the chain passed on its way to the session id permanent, inside the write that binds
// the session as the successor of the chain. The successor holds the conversation now, so a sweep's marker that aged out would send a
// later walk back to the generation it passed. It returns false when a passed generation has no live marker any more, because a sweep's
// marker aged out since the walk: a walk now stops there, so the caller must not bind the session as its successor
func keepPassedFences(ctx context.Context, tx *sql.Tx, chain authority.GenerationChain, id string) (bool, error) {
	for n := 0; ; n++ {
		passed := chain.ID(n)
		if passed == id {
			return true, nil
		}
		kept, err := tx.ExecContext(ctx, `UPDATE retired_sessions SET expires = 0 WHERE session_id = ? AND (expires = 0 OR retired_at > ?)`,
			passed, fenceHorizon())
		if err != nil {
			return false, err
		}
		if changed, err := kept.RowsAffected(); err != nil || changed == 0 {
			return false, err
		}
	}
}

// requireUnpinned refuses as session_pinned a delete whose targets hold a pinned session. A delete that keeps pins runs it on its own
// walk, between the walk and the idle check, so a pin set after the caller's preview, or a pin on a compression step or a delegated
// session that the listing never showed, still refuses the delete
func requireUnpinned(ctx context.Context, q querier, targets []string) error {
	listed, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	var one int
	err = q.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE pinned <> 0 AND id IN (SELECT value FROM json_each(?)) LIMIT 1`,
		string(listed)).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return fault.Refuse(fault.ReasonSessionPinned, "session_id", "the delete would remove a pinned chat")
}

// RetiredSession reports whether the session id carries a live retirement marker: a user's delete retired it, or a sweep retired it
// within the retry horizon.
func (s *store) RetiredSession(ctx context.Context, session string) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return retiredIn(ctx, db, session)
}

// FirstGeneration walks the chain from the generation number start, in one read, and returns the first generation that a new request
// may use: the first whose session id is not retired, with the title, the surface label and the archived flag of its session, or no row
// when no session has the id. A generation whose session a delete retired is passed, so a derived id whose session was deleted moves on
// to its next generation and is never made again. With pinned, a retired generation that holds the tombstone of the pinned sender and
// request id is returned without a row, so an exact retry stays on the generation it was admitted to and is answered from its
// tombstone. Every caller and every restart picks the same generation, because the walk reads only stored rows. A missing chain and a
// negative start are invalid_params.
func (s *store) FirstGeneration(ctx context.Context, chain authority.GenerationChain, pinned *authority.PinnedIdentity,
	start int) (authority.GenerationPick, error) {
	if chain == nil {
		return authority.GenerationPick{}, fault.Refuse(fault.ReasonInvalidParams, "chain", "the request names no chain of session ids")
	}
	if start < 0 {
		return authority.GenerationPick{}, fault.Refuse(fault.ReasonInvalidParams, "start", "the first generation number is below zero")
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return authority.GenerationPick{}, err
	}
	defer done()
	for n := start; ; n++ {
		id := chain.ID(n)
		retired, err := retiredIn(ctx, db, id)
		if err != nil {
			return authority.GenerationPick{}, err
		}
		if !retired {
			row, err := generationRow(ctx, db, id)
			return authority.GenerationPick{Number: n, Session: id, Row: row}, err
		}
		if pinned == nil {
			continue
		}
		var one int
		err = db.QueryRowContext(ctx, `SELECT 1 FROM retired_admissions WHERE principal_id = ? AND session_id = ? AND request_id = ?`,
			string(pinned.Principal), id, pinned.Request).Scan(&one)
		switch {
		case err == nil:
			return authority.GenerationPick{Number: n, Session: id}, nil
		case !errors.Is(err, sql.ErrNoRows):
			return authority.GenerationPick{}, err
		}
	}
}

// generationRow returns the title, the surface label and the archived flag of the session, and nil when no session has the id
func generationRow(ctx context.Context, q querier, id string) (*authority.GenerationRow, error) {
	var row authority.GenerationRow
	var archived int
	err := q.QueryRowContext(ctx, `SELECT COALESCE(title, ''), COALESCE(NULLIF(surface, ''), source), archived FROM sessions WHERE id = ?`,
		id).Scan(&row.Title, &row.Source, &archived)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, err
	}
	row.Archived = archived != 0
	return &row, nil
}

// HasMutationReceipt reports, in one read, whether a mutation receipt exists for the sender, the session and the request id, whatever
// change it answered. A sender, session or request id that is not an identity text is an invalid_params refusal, as ReceiptKey refuses
// it.
func (s *store) HasMutationReceipt(ctx context.Context, principal authority.Principal, session, request string) (bool, error) {
	key, err := authority.ReceiptKey(principal, session, request)
	if err != nil {
		return false, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM mutation_receipts WHERE fingerprint = ?`, key).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// MutationReceipt returns the stored result of a mutation receipt for the sender, the session and the request id, or nil and false when
// none exists.
func (s *store) MutationReceipt(ctx context.Context, principal authority.Principal, session, request string) (map[string]any, bool,
	error) {
	key, err := authority.ReceiptKey(principal, session, request)
	if err != nil {
		return nil, false, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, false, err
	}
	defer done()
	var raw string
	err = db.QueryRowContext(ctx, `SELECT receipt_json FROM mutation_receipts WHERE fingerprint = ?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	var receipt struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil {
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "a stored change receipt is not a JSON object")
	}
	return receipt.Result, true, nil
}

// ExpiringRetirements returns, in one read, the ids among the sessions whose live retirement marker is a sweep's, which ages out at the
// retry horizon. An id that a user's delete retired, an id whose sweep marker aged out and an id without a marker are left out.
func (s *store) ExpiringRetirements(ctx context.Context, ids []string) (map[string]bool, error) {
	expiring := map[string]bool{}
	if len(ids) == 0 {
		return expiring, nil
	}
	listed, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT session_id FROM retired_sessions WHERE session_id IN (SELECT value FROM json_each(?))
		AND expires = 1 AND retired_at > ?`, string(listed), fenceHorizon())
	if err != nil {
		return nil, err
	}
	found, err := collect(rows)
	if err != nil {
		return nil, err
	}
	for _, id := range found {
		expiring[id] = true
	}
	return expiring, nil
}
