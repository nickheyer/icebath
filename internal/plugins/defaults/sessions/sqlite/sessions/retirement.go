package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Write side of the deletion fence. Before removing session rows, retire rejects
// live work, archives settled admissions and ended executions, redacts user text
// from mutation receipts, records retirement markers and media candidates, and
// deletes routes and local receipts. The reaper removes expired tombstones.

const (
	// markDeleted records a permanent user-delete retirement marker.
	markDeleted = `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 0)
		ON CONFLICT(session_id) DO UPDATE SET retired_at = excluded.retired_at, expires = 0`
	// markSwept records an expiring sweep marker without shortening an existing permanent delete marker.
	markSwept = `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 1)
		ON CONFLICT(session_id) DO UPDATE SET retired_at = excluded.retired_at WHERE retired_sessions.expires = 1`
	// changesNaming selects mutation receipts referencing any session ID in the JSON array ?1.
	changesNaming = `SELECT fingerprint, receipt_json FROM mutation_receipts WHERE session_id IN (SELECT value FROM json_each(?1))
		OR CASE WHEN json_valid(receipt_json) THEN json_extract(receipt_json, '$.result.session_id') IN (SELECT value FROM json_each(?1))
		OR json_extract(receipt_json, '$.result.target_message.session_id') IN (SELECT value FROM json_each(?1))
		OR json_extract(receipt_json, '$.result.target_session_id') IN (SELECT value FROM json_each(?1))
		OR json_extract(receipt_json, '$.result.previous_target_session_id') IN (SELECT value FROM json_each(?1)) END
		ORDER BY fingerprint`
)

// changeTranscript lists result fields redacted to null in mutation receipts when a referenced session is deleted.
var changeTranscript = []string{"target_message", "summary", "title"}

// derivedRequests lists request ID prefixes for conversations with derived IDs that retain permanent retirement markers.
var derivedRequests = []string{"bot-chat:", "a2a:"}

// derivedAPI returns the predicate matching sessions with derived IDs (hosted rooms or 16-hex API generations). Its two parameters
// take RoomSource and APISource.
var derivedAPI = sync.OnceValue(func() string {
	return `(source = ? OR (source = ? AND id GLOB 'api-` + strings.Repeat("[0-9a-f]", 16) + `'))`
})

// retire fences ids inside tx before their rows are deleted. It rejects live
// work, archives settled admissions and ended workers, redacts mutation
// receipts, records markers, and removes routes and local receipts.
func retire(ctx context.Context, tx *sql.Tx, ids []string, expiring map[string]bool, mediaRoot string) error {
	if len(ids) == 0 {
		return nil
	}
	at := now()
	if err := refuseLiveWork(ctx, tx, true, ids); err != nil {
		return err
	}
	for _, id := range ids {
		if err := retireAdmissions(ctx, tx, id, at, mediaRoot); err != nil {
			return err
		}
		if err := retireWorkers(ctx, tx, id, at); err != nil {
			return err
		}
	}
	if err := retireChanges(ctx, tx, ids); err != nil {
		return err
	}
	if err := retireRoutes(ctx, tx, ids, expiring, at); err != nil {
		return err
	}
	return retireReceipts(ctx, tx, ids)
}

// retireAdmissions moves settled admissions for session into retired_admissions
// with payloads stripped and results compacted, and deletes the live rows.
func retireAdmissions(ctx context.Context, tx *sql.Tx, session string, at float64, mediaRoot string) error {
	rows, err := tx.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? ORDER BY seq`, session)
	if err != nil {
		return err
	}
	var settled []ledgerRow
	for rows.Next() {
		row, err := scanLedger(rows.Scan)
		if err != nil {
			rows.Close()
			return err
		}
		settled = append(settled, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, row := range settled {
		if err := retireMedia(ctx, tx, inputMedia(row.Payload, row.Request, mediaRoot)); err != nil {
			return err
		}
		// Skip invalid replacement keys because they could never have been written.
		if key, err := replacementKey(row.Principal, row.Session, row.Request); err == nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, key); err != nil {
				return err
			}
		}
		identity := []any{row.ID, string(row.Principal), row.Session, row.Request}
		if err := freeTombstone(ctx, tx, `retired_admissions WHERE (admission_id = ? OR (principal_id = ? AND session_id = ? AND request_id = ?))`,
			identity, "Admission "+row.ID+" in session "+row.Session+" conflicts with a retained tombstone from an earlier delete; "+
				"wait until the 7-day retention window expires to delete again."); err != nil {
			return err
		}
		result := row.Result
		if result.Valid {
			if kept, err := compactStored(result.String); err == nil {
				result = sql.NullString{String: kept, Valid: true}
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO retired_admissions (admission_id, seq, request_id, principal_id, session_id, payload_digest,
			intent, outcome, owner_epoch, generation, result_json, retired_at) VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?, ?)`, row.ID,
			row.Seq, row.Request, string(row.Principal), row.Session, row.Digest, row.Intent, row.Outcome, row.Epoch, row.Generation, result,
			at); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM admissions WHERE session_id = ?`, session)
	return err
}

// keptReceipt stores a retired worker receipt's sequence, payload digest, and finish result.
type keptReceipt struct {
	Sequence int64   `json:"sequence"`
	Digest   string  `json:"payload_digest"`
	Result   *string `json:"result_json"`
}

// retireWorkers moves ended executions for session into retired_workers,
// preserving all receipt digests and only finish receipt results.
func retireWorkers(ctx context.Context, tx *sql.Tx, session string, at float64) error {
	rows, err := tx.QueryContext(ctx, `SELECT execution_id, kind, owner_epoch, generation, last_sequence FROM worker_executions WHERE session_id = ?
		ORDER BY execution_id`, session)
	if err != nil {
		return err
	}
	type ended struct {
		id, kind                    string
		epoch, generation, sequence int64
	}
	var found []ended
	for rows.Next() {
		var e ended
		if err := rows.Scan(&e.id, &e.kind, &e.epoch, &e.generation, &e.sequence); err != nil {
			rows.Close()
			return err
		}
		found = append(found, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(found) == 0 {
		return nil
	}
	closing, err := workers.Digest(session, workers.OpFinish, "{}")
	if err != nil {
		return err
	}
	for _, e := range found {
		receipts, err := keptReceipts(ctx, tx, e.id, closing)
		if err != nil {
			return err
		}
		if err := freeTombstone(ctx, tx, `retired_workers WHERE execution_id = ?`, []any{e.id}, "Execution "+e.id+" in session "+session+
			" conflicts with a retained tombstone from an earlier delete; wait until the 7-day retention window expires to "+
			"delete again."); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO retired_workers (execution_id, session_id, kind, owner_epoch, generation, last_sequence,
			receipts_json, retired_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, e.id, session, e.kind, e.epoch, e.generation, e.sequence, receipts,
			at); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM worker_receipts WHERE execution_id = ?`, e.id); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM worker_executions WHERE session_id = ?`, session)
	return err
}

// keptReceipts returns execution receipts as a JSON array, preserving result_json only on the finish receipt.
func keptReceipts(ctx context.Context, q querier, execution, closing string) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT sequence, payload_digest, result_json FROM worker_receipts WHERE execution_id = ? ORDER BY sequence`,
		execution)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	kept := []keptReceipt{}
	for rows.Next() {
		var receipt keptReceipt
		var result string
		if err := rows.Scan(&receipt.Sequence, &receipt.Digest, &result); err != nil {
			return "", err
		}
		if receipt.Digest == closing {
			receipt.Result = &result
		}
		kept = append(kept, receipt)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	listed, err := json.Marshal(kept)
	return string(listed), err
}

// freeTombstone deletes expired tombstones matching condition, or returns a
// permanent StoreError with taken if an unexpired tombstone exists.
func freeTombstone(ctx context.Context, tx *sql.Tx, condition string, args []any, taken string) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+condition+` AND retired_at <= ?`, append(slices.Clone(args), fenceHorizon())...); err != nil {
		return err
	}
	var one int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM `+condition+` LIMIT 1`, args...).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return err
	}
	return &fault.StoreError{Kind: fault.ErrPermanent, Text: taken}
}

// inputMedia extracts media references from an input payload (attachments,
// native text, hosted documents under mediaRoot, and API turns).
func inputMedia(payload, request, mediaRoot string) []*jsonx.Object {
	value, err := jsonx.DecodeLoose([]byte(payload))
	object, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		return nil
	}
	listed := func(holder string) []*jsonx.Object {
		inner, _ := object.Value(holder).(*jsonx.Object)
		items, _ := inner.Value("media").([]any)
		var refs []*jsonx.Object
		for _, item := range items {
			if reference, ok := item.(*jsonx.Object); ok {
				refs = append(refs, reference)
			}
		}
		return refs
	}
	refs := append(listed("attachments_v1"), listed("native_text_v1")...)
	if text, ok := object.Value("text").(string); ok {
		refs = append(refs, hostedDocuments(request, text, mediaRoot)...)
	}
	return append(refs, listed("api_turn_v1")...)
}

// retireMedia records media references as retirement candidates, skipping entries without a string path.
func retireMedia(ctx context.Context, tx *sql.Tx, refs []*jsonx.Object) error {
	for _, reference := range refs {
		key, value, err := mediaCandidate(reference)
		if err != nil {
			continue
		}
		if err := insertMedia(ctx, tx, key, value); err != nil {
			return err
		}
	}
	return nil
}

// mediaCandidate computes the SHA-256 hex path key and JSON value for
// reference, escaping non-ASCII characters and preserving non-finite numbers.
func mediaCandidate(reference *jsonx.Object) (string, string, error) {
	path, err := refPath(reference)
	if err != nil {
		return "", "", err
	}
	data, err := jsonx.Dumps(reference, jsonx.Style{})
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256([]byte(path))
	return hex.EncodeToString(sum[:]), string(data), nil
}

// insertMedia inserts a media retirement candidate if its key is not already present.
func insertMedia(ctx context.Context, q querier, key, value string) error {
	_, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO retired_media (key, kind, value_json) VALUES (?, ?, ?)`, key,
		string(authority.CandidateMedia), value)
	return err
}

// retireChanges blanks target_message, summary, and title in mutation receipts referencing any session in ids.
func retireChanges(ctx context.Context, tx *sql.Tx, ids []string) error {
	listed, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, changesNaming, string(listed))
	if err != nil {
		return err
	}
	type stored struct{ fingerprint, text string }
	var found []stored
	for rows.Next() {
		var s stored
		if err := rows.Scan(&s.fingerprint, &s.text); err != nil {
			rows.Close()
			return err
		}
		found = append(found, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, s := range found {
		value, err := jsonx.DecodeLoose([]byte(s.text))
		receipt, ok := value.(*jsonx.Object)
		if err != nil || !ok {
			continue
		}
		result, ok := receipt.Value("result").(*jsonx.Object)
		if !ok {
			continue
		}
		blanked := false
		for _, key := range changeTranscript {
			if _, held := result.Get(key); held {
				result.Set(key, nil)
				blanked = true
			}
		}
		if !blanked {
			continue
		}
		text, err := authority.StoredObject(receipt)
		if err != nil {
			data, err := jsonx.Dumps(receipt, jsonx.Style{Compact: true, Sorted: true})
			if err != nil {
				return err
			}
			text = string(data)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE mutation_receipts SET receipt_json = ? WHERE fingerprint = ?`, text, s.fingerprint); err != nil {
			return err
		}
	}
	return nil
}

// retireRoutes writes retirement markers for ids, clears viewer-close and deferred-pick state, and removes matching routes.
func retireRoutes(ctx context.Context, tx *sql.Tx, ids []string, expiring map[string]bool, at float64) error {
	for _, id := range ids {
		mark := markDeleted
		if expiring[id] {
			mark = markSwept
		}
		if _, err := tx.ExecContext(ctx, mark, id, at); err != nil {
			return err
		}
		for _, prefix := range []string{closePrefix, deferredPrefix} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, prefix+id); err != nil {
				return err
			}
		}
	}
	_, err := dropRoutes(ctx, tx, ids)
	return err
}

// retireReceipts deletes local session receipts and adoption bindings targeting or created for ids.
func retireReceipts(ctx context.Context, tx *sql.Tx, ids []string) error {
	listed, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_receipts WHERE target_id IN (SELECT value FROM json_each(?1))
		OR session_id IN (SELECT value FROM json_each(?1))`, string(listed)); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, adoptedPrefix+id); err != nil {
			return err
		}
	}
	return nil
}

// localConversation returns all sorted session IDs in local conversations
// connected to id and whether any uses a derived request prefix.
func localConversation(ctx context.Context, q querier, id string) ([]string, bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT session_id, request_id, target_id, COALESCE(lineage_json, '') FROM session_receipts
		WHERE session_id = ?1 OR target_id = ?1 OR session_id IN (SELECT owner_id FROM session_receipt_segments WHERE segment_id = ?1)`, id)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	members := map[string]bool{id: true}
	derived := false
	for rows.Next() {
		var owner, request, target, lineage string
		if err := rows.Scan(&owner, &request, &target, &lineage); err != nil {
			return nil, false, err
		}
		members[owner], members[target] = true, true
		var segments []any
		if json.Unmarshal([]byte(lineage), &segments) == nil {
			for _, segment := range segments {
				if text, ok := segment.(string); ok {
					members[text] = true
				}
			}
		}
		for _, prefix := range derivedRequests {
			derived = derived || strings.HasPrefix(request, prefix)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return lineageIDs(members), derived, nil
}

// retirePrunable fences the subset of ids safe to clean up now, skipping sessions
// with live work or incomplete local conversations and applying the keep filter until stable.
func retirePrunable(ctx context.Context, tx *sql.Tx, ids []string, mediaRoot string, keep func(ids []string) ([]string, error)) ([]string,
	error) {
	swept := map[string]bool{}
	var unique []string
	for _, id := range ids {
		if !swept[id] {
			swept[id] = true
			unique = append(unique, id)
		}
	}
	conversations := map[string][]string{}
	derived := map[string]bool{}
	var quiet []string
	for _, id := range unique {
		members, fromDoor, err := localConversation(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		conversations[id], derived[id] = members, fromDoor
		removable := true
		for _, member := range members {
			if !swept[member] {
				removable = false
				break
			}
			work, err := liveWork(ctx, tx, member, true)
			if err != nil {
				return nil, err
			}
			if len(work) > 0 {
				removable = false
				break
			}
		}
		if removable {
			quiet = append(quiet, id)
		}
	}
	for keep != nil && len(quiet) > 0 {
		kept, err := keep(quiet)
		if err != nil {
			return nil, err
		}
		held := map[string]bool{}
		for _, id := range kept {
			held[id] = true
		}
		var whole []string
		for _, id := range quiet {
			if held[id] && !slices.ContainsFunc(conversations[id], func(member string) bool { return !held[member] }) {
				whole = append(whole, id)
			}
		}
		settled := len(whole) == len(quiet)
		quiet = whole
		if settled {
			break
		}
	}
	if len(quiet) == 0 {
		return nil, nil
	}
	listed, err := json.Marshal(quiet)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?)) AND `+derivedAPI(), string(listed),
		authority.RoomSource, authority.APISource)
	if err != nil {
		return nil, err
	}
	doors, err := collect(rows)
	if err != nil {
		return nil, err
	}
	for _, id := range doors {
		derived[id] = true
	}
	expiring := map[string]bool{}
	for _, id := range quiet {
		expiring[id] = !derived[id]
	}
	if err := retire(ctx, tx, quiet, expiring, mediaRoot); err != nil {
		return nil, err
	}
	return quiet, nil
}

// pruneTombstones deletes expired retired admissions, retired workers, expiration
// markers, retired epochs, and orphaned mutation receipts past the retry horizon.
func pruneTombstones(ctx context.Context, tx *sql.Tx) error {
	cutoff := fenceHorizon()
	for _, query := range tombstoneReaps {
		if _, err := tx.ExecContext(ctx, query, cutoff); err != nil {
			return err
		}
	}
	return nil
}

// tombstoneReaps deletes tombstones older than cutoff (?1) using the retirement-time indexes.
var tombstoneReaps = []string{
	`DELETE FROM retired_admissions WHERE retired_at <= ?1`,
	`DELETE FROM retired_workers WHERE retired_at <= ?1`,
	`DELETE FROM retired_sessions WHERE expires = 1 AND retired_at <= ?1`,
	`DELETE FROM runtime_epochs WHERE retired_at <= ?1`,
	`DELETE FROM mutation_receipts WHERE created_at <= ?1 AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = mutation_receipts.session_id)
		AND NOT EXISTS (SELECT 1 FROM retired_sessions r WHERE r.session_id = mutation_receipts.session_id AND r.retired_at > ?1)`,
}
