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

	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The steps below are the write side of the deletion fence. Every delete runs retire inside the write that removes the rows, before the
// rows go: it refuses live work, keeps a settled copy of each input and ended execution of the removed sessions, takes the user's words out
// of the change receipts that name them, marks their ids retired, drops the routes and the local receipts that lead to them, and records
// the media their inputs named. A sweep runs retirePrunable, which skips what it can't remove whole. The tombstone reaper runs inside the
// prune's write and deletes what aged past the retry horizon. The read side is in retired.go

const (
	// markDeleted writes the marker of a user's delete, which stays for good, over any marker the id had
	markDeleted = `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 0)
		ON CONFLICT(session_id) DO UPDATE SET retired_at = excluded.retired_at, expires = 0`
	// markSwept writes the marker of a sweep, which ages out at the retry horizon. It starts the horizon of a sweep's marker that is there
	// again, and never shortens the marker of a user's delete
	markSwept = `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 1)
		ON CONFLICT(session_id) DO UPDATE SET retired_at = excluded.retired_at WHERE retired_sessions.expires = 1`
	// changesNaming selects the change receipts that name one of the sessions in ?1, a JSON list: by the session the change was made to,
	// or by a session its result names as the change's session, the session of the message it targeted, its target or its target before
	changesNaming = `SELECT fingerprint, receipt_json FROM mutation_receipts WHERE session_id IN (SELECT value FROM json_each(?1))
		OR CASE WHEN json_valid(receipt_json) THEN json_extract(receipt_json, '$.result.session_id') IN (SELECT value FROM json_each(?1))
		OR json_extract(receipt_json, '$.result.target_message.session_id') IN (SELECT value FROM json_each(?1))
		OR json_extract(receipt_json, '$.result.target_session_id') IN (SELECT value FROM json_each(?1))
		OR json_extract(receipt_json, '$.result.previous_target_session_id') IN (SELECT value FROM json_each(?1)) END
		ORDER BY fingerprint`
)

// changeTranscript holds the keys of a change result that carry what the user wrote or read: the message a rewind targeted, a summary and
// a title. The receipt of a change that names a removed session keeps every other key, so an exact retry still answers, and these read
// null
var changeTranscript = []string{"target_message", "summary", "title"}

// derivedRequests begin the request ids of the local conversations whose ids a door derives: a bot's Bot Session and the context of an
// agent that called over A2A. Such a conversation resumes on the next generation of its id, so a sweep's marker of one stays for good
var derivedRequests = []string{"bot-chat:", "a2a:"}

// derivedAPI holds for a session whose id a door derived: a hosted room member, or an API session whose id is api- and 16 lowercase hex
// digits, the form APIGeneration gives a later generation. Its two arguments are authority.RoomSource and authority.APISource
var derivedAPI = `(source = ? OR (source = ? AND id GLOB 'api-` + strings.Repeat("[0-9a-f]", 16) + `'))`

// retire fences the sessions with the ids inside the caller's write, before their rows go. Live work on any of them refuses the whole
// delete, unknown_execution when any work has an unknown outcome and session_busy otherwise. Then, in this order: each settled input of a
// session moves to retired_admissions without its payload and lineage and with its result compacted, after the media its payload named
// are recorded as retirement candidates; each ended execution moves to retired_workers with the digests of its receipts and only the
// result of its finish; the change receipts that name a session lose the user's words; each id gets its marker, a sweep's for the ids in
// expiring and a user's delete for the rest, and the records kept under the id in state_meta and every route naming it go; last the
// local receipts that route to a session or were created as one go, with the adoption binding of each id. mediaRoot is the folder whose
// hosted documents count as media of an input, none when it is empty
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

// retireAdmissions moves the settled inputs of the session to retired_admissions at the time and deletes them from the ledger. A copy keeps
// what an exact retry compares and answers: the sender, the request id, the payload digest, the intent, the outcome, the fence of its turn
// and the result, compacted the way the settled result compaction compacts it. A result that does not decode is kept as stored, and its
// replay refuses it as a live one would. The binding a replacing input kept to the input it retired goes too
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
		// A key that can't be formed was never written, so only a key that forms is deleted
		if key, err := replacementKey(row.Principal, row.Session, row.Request); err == nil {
			if _, err := tx.ExecContext(ctx, `DELETE FROM state_meta WHERE key = ?`, key); err != nil {
				return err
			}
		}
		identity := []any{row.ID, string(row.Principal), row.Session, row.Request}
		if err := freeTombstone(ctx, tx, `retired_admissions WHERE (admission_id = ? OR (principal_id = ? AND session_id = ? AND request_id = ?))`,
			identity, "The input "+row.ID+" of session "+row.Session+" has the id or the sender and request id of an input whose record an "+
				"earlier delete of the session kept, so nothing was deleted. Delete the session again once that record is a week old."); err != nil {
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

// keptReceipt is one receipt of an ended execution as its tombstone keeps it: its place in the stream, the digest of its payload, and its
// result only for the finish of the execution
type keptReceipt struct {
	Sequence int64   `json:"sequence"`
	Digest   string  `json:"payload_digest"`
	Result   *string `json:"result_json"`
}

// retireWorkers moves the ended executions of the session to retired_workers at the time and deletes them with their receipts. A copy
// keeps the digest of every receipt, so a late duplicate with other content is still known as a conflict, and the result of the finish
// receipt only: every other result is a read of the user's history or context, which must not outlive the delete, also when it is the last
// receipt of an execution that settled without a finish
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
		if err := freeTombstone(ctx, tx, `retired_workers WHERE execution_id = ?`, []any{e.id}, "The execution "+e.id+" of session "+session+
			" has the id of an execution whose record an earlier delete kept, so nothing was deleted. Delete the session again once that "+
			"record is a week old."); err != nil {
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

// keptReceipts returns the receipts of the execution as its tombstone keeps them, in stream order, as a JSON list: the result stays only
// on a receipt whose payload digest is closing, the digest of the finish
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

// freeTombstone makes room for the tombstone of an input or an execution, which the condition over a tombstone table matches with its
// arguments. A matching tombstone past the retry horizon is deleted, as the reaper deletes it. One within the horizon is the record of an
// earlier delete that an exact retry still reads, so it is refused as a permanent store error with the sentence taken, and the delete
// changes nothing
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

// inputMedia returns the media references the stored payload of an input names: its attachments, its native text media, the documents a
// hosted prompt names under mediaRoot, and the media of an API turn, in that order. A payload that is not a JSON object names none, and an
// item of a media list that is not an object is left out, so a damaged payload never stops a delete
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

// retireMedia records the references as media retirement candidates inside the caller's write, the first record of a path winning. A
// reference without a text path can't name a file to collect and is left out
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

// mediaCandidate returns the retired_media key and value of a media reference: the SHA-256 digest in lowercase hex over its path, and the
// reference as json.dumps writes it with its defaults, keys in their order and text past ASCII escaped, so a lone surrogate in a path is
// kept and the text is valid UTF-8, and a number JSON has no form for is written as NaN, Infinity or -Infinity, which jsonx.DecodeLoose
// reads back. A reference without a text path is a permanent store error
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

// insertMedia records one media retirement candidate under the key inside the caller's write, unless the key is recorded already
func insertMedia(ctx context.Context, q querier, key, value string) error {
	_, err := q.ExecContext(ctx, `INSERT OR IGNORE INTO retired_media (key, kind, value_json) VALUES (?, ?, ?)`, key,
		string(authority.CandidateMedia), value)
	return err
}

// retireChanges takes the user's words out of every change receipt that names one of the sessions: the target message, the summary and
// the title its result carries read null, and every other key, the digest and the ids stay, so an exact retry of the change still
// answers. A receipt that is not a JSON object, or whose result is not one, keeps what it has. A receipt that holds a number JSON has no
// form for has no canonical text, so it is written as json.dumps writes it, which jsonx.DecodeLoose reads back, and its words go too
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

// retireRoutes marks each id retired at the time, a sweep's marker for an id in expiring and a user's delete for the rest, deletes the
// viewer close and the deferred pick kept under the id, and then deletes every route, in any scope, whose entry names one of the ids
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

// retireReceipts deletes the local receipts that route to one of the sessions or whose creation id is one of them, with their segments,
// and the adoption binding of each id. A receipt carries the launch request of its conversation, so it goes exactly when its route does.
// The API bindings, the declared conversation keys and the history controls of a session go with its row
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

// localConversation returns the sessions of every local conversation that holds the session, sorted, and whether one of them is derived.
// A conversation holds the session when its receipt was created as the session, routes to it or lists it as a segment, and it holds its
// creation id, its target and every segment of its stored lineage. The session alone is returned when no receipt holds it. A stored
// lineage that is not a list names no segment, so a damaged receipt never stops the reads of another session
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

// retirePrunable is the sweep form of retire: it fences only the sessions among ids that it can remove now, inside the caller's write,
// and returns them in the order of ids, each once. A session is skipped while any session of its local conversation has live work, so one busy
// conversation never stops a whole sweep, and while its conversation is not swept whole, so a sweep never strands the other segments of a
// conversation. keep, when set, narrows the sessions further, and is asked again on what is left until it keeps every session it is
// given, each conversation still whole. The marker of a fenced session ages out at the retry horizon, unless a door derived its id: a
// session of a derived local conversation, a hosted room member, or an API session of a later generation, whose next turn moves to the
// next generation and must never come back to the swept one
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
	rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE id IN (SELECT value FROM json_each(?)) AND `+derivedAPI, string(listed),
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

// pruneTombstones deletes, inside the prune's write, the tombstones older than the retry horizon, the cutoff retiredIn reads: the retired
// copies of inputs and executions, the markers of sweeps, the epochs of processes retired before it, and the change receipts of sessions
// that are gone and whose retirement is past it too. A user's delete keeps its marker for good, because without it a deleted id could be
// created, admitted to or handed out as a generation again
func pruneTombstones(ctx context.Context, tx *sql.Tx) error {
	cutoff := fenceHorizon()
	for _, query := range tombstoneReaps {
		if _, err := tx.ExecContext(ctx, query, cutoff); err != nil {
			return err
		}
	}
	return nil
}

// tombstoneReaps are the statements of pruneTombstones, each bound to the cutoff as ?1. The retired copies and the sweep markers are found
// through their indexes on the retirement time, so a reap reads only what aged out; a live epoch has no retirement time and stays
var tombstoneReaps = []string{
	`DELETE FROM retired_admissions WHERE retired_at <= ?1`,
	`DELETE FROM retired_workers WHERE retired_at <= ?1`,
	`DELETE FROM retired_sessions WHERE expires = 1 AND retired_at <= ?1`,
	`DELETE FROM runtime_epochs WHERE retired_at <= ?1`,
	`DELETE FROM mutation_receipts WHERE created_at <= ?1 AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.id = mutation_receipts.session_id)
		AND NOT EXISTS (SELECT 1 FROM retired_sessions r WHERE r.session_id = mutation_receipts.session_id AND r.retired_at > ?1)`,
}
