package sessions

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Admission ledger reads, unknown-turn marking, and settled API payload compaction.

const (
	// ledgerRetained replaces an inline image URL in a compacted API payload, followed by its SHA-256 digest.
	ledgerRetained = "icebath-retained:"
	// ledgerBatch is the maximum number of IDs queried per batch in TerminalIDs.
	ledgerBatch = 500
)

// ledgerImageTypes returns the map from supported inline image MIME types to file extensions.
var ledgerImageTypes = sync.OnceValue(func() map[string]string {
	return map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}
})

// ledgerCandidates selects terminal API admissions that still contain inline images alongside
// stored media or client history outside the Responses API.
const ledgerCandidates = `status = 'terminal' AND substr(principal_id, 1, 4) = 'api:' AND ((json_type(payload_json, '$.api_turn_v1.media')
	IS NOT NULL AND payload_json LIKE '%data:image/%') OR (json_type(payload_json, '$.api_turn_v1.history') = 'array'
	AND request_id NOT LIKE 'responses:%'))`

// MarkUnknown transitions a started turn to unknown status after settlement failure and settles
// delivered steering transfers as interrupted while requeueing undelivered transfers.
func (l ledger) MarkUnknown(ctx context.Context, fence authority.Fence, admission string, transfers map[string]bool) (authority.AdmissionStatus, error) {
	s := l.s
	var status authority.AdmissionStatus
	var session string
	var marked bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		marked = false
		if err := s.fence(ctx, tx, fence.Epoch); err != nil {
			return err
		}
		row, err := admissionRow(ctx, tx, admission)
		if err != nil {
			return err
		}
		session = row.Session
		stale := fault.Refuse(fault.ReasonStaleGeneration, "generation", "turn is not the active turn in this process")
		if !fencedBy(row, fence) {
			return stale
		}
		status = authority.AdmissionStatus(row.Status)
		switch status {
		case authority.AdmissionTerminal, authority.AdmissionUnknown:
			return nil
		case authority.AdmissionStarted:
		default:
			return stale
		}
		if err := s.admissionSession(ctx, tx, row.Session); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'unknown' WHERE admission_id = ?`, admission); err != nil {
			return err
		}
		// Mark delivered steering inputs interrupted, and requeue undelivered inputs.
		if err := settleSteerTransfers(ctx, tx, fence, transfers, authority.AdmissionOutcome(authority.AdmissionUnknown)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, row.Session); err != nil {
			return err
		}
		status, marked = authority.AdmissionUnknown, true
		return nil
	})
	if err != nil {
		return "", typed(err, session)
	}
	if marked {
		s.changed(session)
	}
	return status, nil
}

// ledgerSnapshot runs fn across a consistent read view, reusing any active OneRead view and avoiding multi-statement read transactions
// under rollback journals unless retries remain inconsistent.
func (s *store) ledgerSnapshot(ctx context.Context, fn func(q querier) error) error {
	if v := viewIn(ctx, s); v != nil {
		if v.db != nil {
			return translate(v.path, fn(v.db))
		}
		return s.readRetrying(ctx, func(db *sql.DB) error { return fn(db) })
	}
	for range 3 {
		consistent, err := s.snapshot(ctx, fn)
		if err != nil {
			return err
		}
		if consistent {
			return nil
		}
	}
	return s.readRetrying(ctx, func(db *sql.DB) error {
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		return fn(tx)
	})
}

// ledgerAdmissions scans rows selected by ledgerColumns or tombstoneColumns into Admission values.
func ledgerAdmissions(rows *sql.Rows) ([]authority.Admission, error) {
	found, err := scanLedgers(rows)
	if err != nil {
		return nil, err
	}
	out := make([]authority.Admission, 0, len(found))
	for _, row := range found {
		admission, err := row.admission()
		if err != nil {
			return nil, err
		}
		out = append(out, admission)
	}
	return out, nil
}

// ledgerQuery executes a query selecting ledgerColumns and decodes the resulting admissions.
func (s *store) ledgerQuery(ctx context.Context, query string, args ...any) ([]authority.Admission, error) {
	var out []authority.Admission
	err := s.readRetrying(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		out, err = ledgerAdmissions(rows)
		return err
	})
	return out, err
}

// Find returns the live admission matching principal, session, and request ID, or nil if absent.
func (l ledger) Find(ctx context.Context, principal authority.Principal, session, request string) (*authority.Admission, error) {
	found, err := l.s.ledgerQuery(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE principal_id = ? AND session_id = ? AND request_id = ?`,
		string(principal), session, request)
	if err != nil || len(found) == 0 {
		return nil, err
	}
	return &found[0], nil
}

// Match returns live admissions matching filter in sequence order, followed by retired API rows when requested.
func (l ledger) Match(ctx context.Context, filter authority.AdmissionFilter) ([]authority.Admission, error) {
	var where []string
	var args []any
	given := func(column string, value *string) {
		if value != nil {
			where, args = append(where, column+" = ?"), append(args, *value)
		}
	}
	var principal *string
	if filter.Principal != nil {
		text := string(*filter.Principal)
		principal = &text
	}
	given("principal_id", principal)
	given("session_id", filter.Session)
	given("request_id", filter.Request)
	given("admission_id", filter.Admission)
	var out []authority.Admission
	err := l.s.ledgerSnapshot(ctx, func(q querier) error {
		out = nil
		rows, err := q.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions`+whereSQL(where)+` ORDER BY seq`, args...)
		if err != nil {
			return err
		}
		if out, err = ledgerAdmissions(rows); err != nil {
			return err
		}
		if !filter.Retired || filter.Request == nil {
			return nil
		}
		api := authority.PrincipalAPI.Prefix()
		retiredWhere := append([]string{"substr(principal_id, 1, ?) = ?"}, where...)
		retiredArgs := append([]any{len(api), api}, args...)
		rows, err = q.QueryContext(ctx, `SELECT `+tombstoneColumns+` FROM retired_admissions`+whereSQL(retiredWhere)+` ORDER BY seq`, retiredArgs...)
		if err != nil {
			return err
		}
		retired, err := ledgerAdmissions(rows)
		out = append(out, retired...)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// List returns admissions for session in sequence order, or only pending rows when pending is true.
func (l ledger) List(ctx context.Context, session string, pending bool) ([]authority.Admission, error) {
	// Enumerate pending statuses explicitly to constrain the query within the session index range.
	if pending {
		return l.s.ledgerQuery(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? AND status IN ('queued', 'started', 'unknown')
			ORDER BY seq`, session)
	}
	return l.s.ledgerQuery(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? ORDER BY seq`, session)
}

// Get returns the live or retired admission matching admission ID, or nil if not found.
func (l ledger) Get(ctx context.Context, admission string) (*authority.Admission, error) {
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	row, err := admissionRow(ctx, db, admission)
	if refusal, ok := fault.Refused(err); ok && refusal.Reason == fault.ReasonNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	found, err := row.admission()
	if err != nil {
		return nil, err
	}
	return &found, nil
}

// Latest returns the newest admission for session with the top-level key marker in its payload, or nil.
func (l ledger) Latest(ctx context.Context, session, marker string) (*authority.Admission, error) {
	var newest *authority.Admission
	err := l.s.ledgerSnapshot(ctx, func(q querier) error {
		newest = nil
		// Probing each status index in descending sequence order avoids sorting the full session history.
		for _, status := range authority.Statuses() {
			rows, err := q.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? AND status = ?
				AND json_type(payload_json) = 'object' AND EXISTS (SELECT 1 FROM json_each(admissions.payload_json) WHERE key = ?)
				ORDER BY seq DESC LIMIT 1`, session, string(status), marker)
			if err != nil {
				return err
			}
			found, err := ledgerAdmissions(rows)
			if err != nil {
				return err
			}
			if len(found) > 0 && (newest == nil || found[0].Seq > newest.Seq) {
				newest = &found[0]
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return newest, nil
}

// SettledResult returns the admission (live or retired) and its decoded result, optionally fenced to an owner.
func (l ledger) SettledResult(ctx context.Context, admission string, fence *authority.Fence) (*authority.AdmissionResult, error) {
	var answer *authority.AdmissionResult
	var session string
	err := l.s.ledgerSnapshot(ctx, func(q querier) error {
		answer = nil
		if fence != nil {
			if err := l.s.fence(ctx, q, fence.Epoch); err != nil {
				return err
			}
		}
		row, err := admissionRow(ctx, q, admission)
		if err != nil {
			return err
		}
		session = row.Session
		if fence != nil && !fencedBy(row, *fence) {
			return fault.Refuse(fault.ReasonStaleGeneration, "generation", "input belongs to another turn")
		}
		record, err := row.admission()
		if err != nil {
			return err
		}
		if row.Status != string(authority.AdmissionTerminal) {
			if fence != nil {
				answer = &authority.AdmissionResult{Admission: record}
			}
			return nil
		}
		if !row.Result.Valid {
			if fence != nil {
				return fault.Refuse(fault.ReasonStorageUnavailable, "result_json", "settled turn has no stored result")
			}
			return nil
		}
		result, err := loadResult(row.Result.String)
		if err != nil {
			return err
		}
		answer = &authority.AdmissionResult{Admission: record, Result: result}
		return nil
	})
	if err != nil {
		return nil, typed(err, session)
	}
	return answer, nil
}

// RetiredReplay returns the retired admission for an input to a deleted session, or nil if the session is live.
func (l ledger) RetiredReplay(ctx context.Context, in authority.Input) (*authority.Admission, error) {
	return l.s.retryRetired(ctx, in)
}

// PendingTargets returns the set of session IDs with an admission in any of statuses (optionally filtered by principal).
func (l ledger) PendingTargets(ctx context.Context, statuses []authority.AdmissionStatus, principal *authority.Principal) (map[string]bool, error) {
	out := map[string]bool{}
	if len(statuses) == 0 {
		return out, nil
	}
	where := []string{"status IN (" + marks(len(statuses)) + ")"}
	args := make([]any, 0, len(statuses)+1)
	for _, status := range statuses {
		args = append(args, string(status))
	}
	if principal != nil {
		where, args = append(where, "principal_id = ?"), append(args, string(*principal))
	}
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT session_id FROM admissions`+whereSQL(where), args...)
	if err != nil {
		return nil, err
	}
	found, err := collect(rows)
	if err != nil {
		return nil, err
	}
	for _, session := range found {
		out[session] = true
	}
	return out, nil
}

// ListUnknown returns all admissions in unknown status in sequence order.
func (l ledger) ListUnknown(ctx context.Context) ([]authority.Admission, error) {
	return l.s.ledgerQuery(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE status = 'unknown' ORDER BY seq`)
}

// HasPending reports whether any session in ids (all sessions if empty) has an admission in statuses
// (any status if statuses is nil, or no match for a non-nil empty slice).
func (l ledger) HasPending(ctx context.Context, ids []string, statuses []authority.AdmissionStatus) (bool, error) {
	var where []string
	var args []any
	if len(ids) > 0 {
		list, err := json.Marshal(ids)
		if err != nil {
			return false, err
		}
		where, args = append(where, "session_id IN (SELECT value FROM json_each(?))"), append(args, string(list))
	}
	if statuses != nil {
		where = append(where, "status IN ("+marks(len(statuses))+")")
		for _, status := range statuses {
			args = append(args, string(status))
		}
	}
	db, done, err := l.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM admissions`+whereSQL(where)+` LIMIT 1`, args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// Busy reports whether session has any pending admission or session/target has any live or unknown worker execution.
func (l ledger) Busy(ctx context.Context, session, target string) (bool, error) {
	db, done, err := l.s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	var one int
	err = db.QueryRowContext(ctx, `SELECT 1 FROM admissions WHERE session_id = ? AND status IN ('queued', 'started', 'unknown')
		UNION ALL SELECT 1 FROM worker_executions WHERE session_id IN (?, ?) AND status IN ('registered', 'running', 'unknown') LIMIT 1`,
		session, session, target).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// WebhookPayloads returns payloads for non-automated webhook admissions matching chat in sequence order.
func (l ledger) WebhookPayloads(ctx context.Context, chat string) ([]*jsonx.Object, error) {
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT payload_json FROM admissions WHERE json_extract(payload_json, '$.native_text_v1.source.chat_id') = ?
		AND json_extract(payload_json, '$.native_text_v1.source.platform') = 'webhook'
		AND json_extract(payload_json, '$.native_text_v1.automation') IS NULL ORDER BY seq`, chat)
	if err != nil {
		return nil, err
	}
	texts, err := collect(rows)
	if err != nil {
		return nil, err
	}
	out := make([]*jsonx.Object, 0, len(texts))
	for _, text := range texts {
		payload, err := storedPayload(text)
		if err != nil {
			return nil, err
		}
		out = append(out, payload)
	}
	return out, nil
}

// UnfinalizedWebhooks returns IDs of terminal non-automated webhook admissions in unended webhook sessions.
func (l ledger) UnfinalizedWebhooks(ctx context.Context) ([]string, error) {
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT a.admission_id FROM sessions AS s JOIN admissions AS a ON a.session_id = s.id
		WHERE s.surface = 'webhook' AND s.ended_at IS NULL AND a.status = 'terminal' AND a.generation IS NOT NULL
		AND json_extract(a.payload_json, '$.native_text_v1.source.platform') = 'webhook'
		AND json_extract(a.payload_json, '$.native_text_v1.automation') IS NULL ORDER BY a.seq`)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// TerminalIDs returns the subset of admissions that are terminal in live or retired tables.
func (l ledger) TerminalIDs(ctx context.Context, admissions []string) (map[string]bool, error) {
	out := map[string]bool{}
	err := l.s.ledgerSnapshot(ctx, func(q querier) error {
		clear(out)
		for start := 0; start < len(admissions); start += ledgerBatch {
			chunk := admissions[start:min(start+ledgerBatch, len(admissions))]
			for _, query := range []string{
				`SELECT admission_id FROM admissions WHERE status = 'terminal' AND admission_id IN (` + marks(len(chunk)) + `)`,
				`SELECT admission_id FROM retired_admissions WHERE admission_id IN (` + marks(len(chunk)) + `)`,
			} {
				rows, err := q.QueryContext(ctx, query, strings2any(chunk)...)
				if err != nil {
					return err
				}
				found, err := collect(rows)
				if err != nil {
					return err
				}
				for _, id := range found {
					out[id] = true
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// CompactionCandidates returns IDs of terminal API admissions eligible for payload compaction.
func (l ledger) CompactionCandidates(ctx context.Context) ([]string, error) {
	db, done, err := l.s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT admission_id FROM admissions WHERE `+ledgerCandidates+` ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	return collect(rows)
}

// CompactAPIPayloads compacts eligible API payloads in one write transaction and returns the updated row count.
func (l ledger) CompactAPIPayloads(ctx context.Context, admissions []string) (int, error) {
	if len(admissions) == 0 {
		return 0, nil
	}
	written := 0
	err := l.s.write(ctx, func(tx *sql.Tx) error {
		written = 0
		for _, id := range admissions {
			var payload, request string
			err := tx.QueryRowContext(ctx, `SELECT payload_json, request_id FROM admissions WHERE `+ledgerCandidates+` AND admission_id = ?`, id).
				Scan(&payload, &request)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return err
			}
			object, err := storedPayload(payload)
			if err != nil {
				return err
			}
			compacted := compactAPIPayload(object, request)
			if compacted == nil {
				continue
			}
			stored, err := authority.StoredObject(compacted)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE admissions SET payload_json = ? WHERE admission_id = ?`, stored, id); err != nil {
				return err
			}
			written++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return written, nil
}

// compactAPIPayload strips inline images matching committed media and non-Responses client history,
// returning nil if nothing changes. Compacted payloads always preserve the text key.
func compactAPIPayload(payload *jsonx.Object, request string) *jsonx.Object {
	data, ok := payload.Value("api_turn_v1").(*jsonx.Object)
	if !ok {
		return nil
	}
	text := compactImages(payload.Value("text"), data.Value("media"))
	_, history := data.Value("history").([]any)
	drop := history && !strings.HasPrefix(request, "responses:")
	if text == nil && !drop {
		return nil
	}
	out := payload.Clone()
	if text != nil {
		out.Set("text", text)
	} else {
		out.Set("text", payload.Value("text"))
	}
	if drop {
		kept := data.Clone()
		kept.Set("history", nil)
		out.Set("api_turn_v1", kept)
	}
	return out
}

// compactImages replaces inline base64 images matching committed media digests with ledgerRetained references,
// returning nil if nothing changes.
func compactImages(content, media any) []any {
	parts, ok := content.([]any)
	references, _ := media.([]any)
	if !ok || len(references) == 0 {
		return nil
	}
	next := 0
	out := make([]any, 0, len(parts))
	changed := false
	for _, part := range parts {
		object, _ := part.(*jsonx.Object)
		image, _ := object.Value("image_url").(*jsonx.Object)
		url, _ := image.Value("url").(string)
		if kind, _ := object.Value("type").(string); kind != "image_url" || url == "" {
			out = append(out, part)
			continue
		}
		decoded, ok := imageBytes(url)
		if !ok {
			out = append(out, part)
			continue
		}
		digest := ""
		if next < len(references) {
			reference, _ := references[next].(*jsonx.Object)
			digest, _ = reference.Value("sha256").(string)
			next++
		}
		sum := sha256.Sum256(decoded)
		if digest == "" || hex.EncodeToString(sum[:]) != digest {
			out = append(out, part)
			continue
		}
		replaced := image.Clone()
		replaced.Set("url", ledgerRetained+digest)
		kept := object.Clone()
		kept.Set("image_url", replaced)
		out = append(out, kept)
		changed = true
	}
	if !changed {
		return nil
	}
	return out
}

// imageBytes decodes a base64 PNG, JPEG, GIF, or WebP data URL without line breaks, returning false otherwise.
func imageBytes(url string) ([]byte, bool) {
	header, encoded, _ := strings.Cut(url, ",")
	if len(header) < len("data:") || !strings.EqualFold(header[:len("data:")], "data:") {
		return nil, false
	}
	kind, _, _ := strings.Cut(header[len("data:"):], ";")
	if _, ok := ledgerImageTypes()[strings.ToLower(strings.TrimSpace(kind))]; !ok || !strings.Contains(strings.ToLower(header), ";base64") {
		return nil, false
	}
	if strings.ContainsAny(encoded, "\r\n") {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	return data, true
}
