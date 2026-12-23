package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// Read side of the deletion fence. Deletes record every removed ID in
// retired_sessions so create, admission, and routing skip it: user deletes
// never expire, while sweep markers expire at RetryHorizon.

// fenceHorizon returns the timestamp before which sweep retirement markers expire.
func fenceHorizon() float64 {
	return now() - authority.RetryHorizon.Seconds()
}

// retiredIn reports whether id has an active retirement marker (permanent user delete or unexpired sweep).
func retiredIn(ctx context.Context, q querier, id string) (bool, error) {
	var one int
	err := q.QueryRowContext(ctx, `SELECT 1 FROM retired_sessions WHERE session_id = ? AND (expires = 0 OR retired_at > ?)`, id,
		fenceHorizon()).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// createConflict checks whether id can be created, returning *fault.Conflict if
// live, *fault.Retired if retired, or nil if free.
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

// keepPassedFences makes all retirement markers skipped before id permanent
// inside tx. It returns false if any skipped marker expired before binding.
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

// requireUnpinned returns session_pinned if any session in targets is pinned.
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
	return fault.Refuse(fault.ReasonSessionPinned, "session_id", "cannot delete a pinned session")
}

// RetiredSession reports whether session has an active retirement marker.
func (s *store) RetiredSession(ctx context.Context, session string) (bool, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	return retiredIn(ctx, db, session)
}

// FirstGeneration walks chain from start and returns the first non-retired
// generation (with its row metadata if present), or a retired generation
// matching pinned for tombstone replay.
func (s *store) FirstGeneration(ctx context.Context, chain authority.GenerationChain, pinned *authority.PinnedIdentity,
	start int) (authority.GenerationPick, error) {
	if chain == nil {
		return authority.GenerationPick{}, fault.Refuse(fault.ReasonInvalidParams, "chain", "chain is required")
	}
	if start < 0 {
		return authority.GenerationPick{}, fault.Refuse(fault.ReasonInvalidParams, "start", "start must be non-negative")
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

// generationRow returns the title, surface/source label, and archived flag for id, or nil if missing.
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

// HasMutationReceipt reports whether a mutation receipt exists for principal, session, and request.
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

// MutationReceipt returns the stored result for principal, session, and request, or (nil, false, nil) if absent.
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
		return nil, false, fault.Refuse(fault.ReasonStorageUnavailable, "receipt_json", "stored mutation receipt is not a JSON object")
	}
	return receipt.Result, true, nil
}

// ExpiringRetirements returns the subset of ids with an unexpired sweep retirement marker.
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
