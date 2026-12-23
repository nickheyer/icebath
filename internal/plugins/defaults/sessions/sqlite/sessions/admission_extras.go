package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// Admission write-path helpers: pre-insert extras (replacement, superseding, API target claim,
// /retry transcript rewrite, hosted membership check, queued completion fold), turn-boundary
// closing notices, and settled result compaction/decoding.

const (
	// ledgerFailedTurn is the display kind for a turn-closing boundary message. Clients render it
	// as an icebath notice, and the model treats it as the end of the turn.
	ledgerFailedTurn = "failed_turn"
	// ledgerHedged is the default boundary notice when turn effects are uncertain.
	ledgerHedged = "This turn did not finish. Some of its actions may already have run, so check what they did before you send it again."
	// ledgerChainCap limits traversal along a session's compression continuation chain.
	ledgerChainCap = 100
	// ledgerFolded replaces the text of a queued completion folded into a later batch.
	ledgerFolded = "[folded into a later completion batch]"
)

// admissionExtras returns a transaction callback that runs pre-insert checks in contract order:
// replacement, superseding, API target claim, /retry transcript rewrite, hosted membership guard,
// and completion folding. It records guard release callbacks in held and modified session IDs in touched.
func (s *store) admissionExtras(ctx context.Context, in authority.Input, held *[]func(), touched *[]string) func(tx *sql.Tx) error {
	return func(tx *sql.Tx) error {
		if in.Replaces != "" {
			key, err := replacementKey(in.Principal, in.Session, in.Request)
			if err != nil {
				return err
			}
			if err := retireReplaced(ctx, tx, in.Replaces, key); err != nil {
				return err
			}
		}
		if in.Supersedes != "" {
			if err := supersedeQueued(ctx, tx, in.Supersedes, in.Session, "supersedes"); err != nil {
				return err
			}
		}
		if in.Target != nil {
			if err := claimAPITarget(ctx, tx, in); err != nil {
				return err
			}
			*touched = append(*touched, in.Session)
		}
		if in.Rewrite != nil {
			session, err := s.rewriteIn(ctx, tx, in.Rewrite)
			if err != nil {
				return err
			}
			*touched = append(*touched, session)
		}
		if in.Hosted != nil {
			// Run the membership check under the transaction snapshot so revocation cannot race commit.
			if err := s.fence(ctx, tx, in.Epoch); err != nil {
				return err
			}
			release, err := in.Hosted.Hold(ctx, authority.GuardSubmit)
			if err != nil {
				return err
			}
			if release != nil {
				*held = append(*held, release)
			}
		}
		if in.Fold != nil {
			return foldQueued(ctx, tx, *in.Fold, in.Session)
		}
		return nil
	}
}

// supersedeQueued cancels a queued admission on the session, or returns stale_generation for field if it already left the queue.
func supersedeQueued(ctx context.Context, tx *sql.Tx, admission, session, field string) error {
	moved, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, settled_at = ? WHERE admission_id = ? AND session_id = ?
		AND status = 'queued'`, string(authority.OutcomeCancelled), now(), admission, session)
	if err != nil {
		return err
	}
	if n, err := moved.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return fault.Refuse(fault.ReasonStaleGeneration, field, "queued input is no longer in the session queue")
}

// foldQueued absorbs a queued completion into the incoming admission if no unskipped queued inputs follow it.
// It cancels the target, replaces its text with ledgerFolded, and clears its automation identities.
func foldQueued(ctx context.Context, tx *sql.Tx, fold authority.QueuedFold, session string) error {
	stale := fault.Refuse(fault.ReasonStaleGeneration, "fold", "completion to fold is no longer the last queued input for the session")
	var seq int64
	var payload string
	err := tx.QueryRowContext(ctx, `SELECT seq, payload_json FROM admissions WHERE admission_id = ? AND session_id = ? AND status = 'queued'`,
		fold.Admission, session).Scan(&seq, &payload)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return stale
	case err != nil:
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT admission_id FROM admissions WHERE session_id = ? AND status = 'queued' AND seq > ?`, session, seq)
	if err != nil {
		return err
	}
	later, err := collect(rows)
	if err != nil {
		return err
	}
	for _, id := range later {
		if !slices.Contains(fold.Skip, id) {
			return stale
		}
	}
	if err := supersedeQueued(ctx, tx, fold.Admission, session, "fold"); err != nil {
		return err
	}
	object, err := storedPayload(payload)
	if err != nil {
		return err
	}
	object.Set("text", ledgerFolded)
	if automation := automationOf(object); automation != nil {
		automation.Delete("identities")
	}
	stored, err := authority.StoredObject(object)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE admissions SET payload_json = ? WHERE admission_id = ?`, stored, fold.Admission)
	return err
}

// automationOf returns the local_automation_v1 or native_text_v1.automation JSON object from payload, or nil if absent.
func automationOf(payload *jsonx.Object) *jsonx.Object {
	if local := payload.Value("local_automation_v1"); jsonx.Truthy(local) {
		object, _ := local.(*jsonx.Object)
		return object
	}
	native, _ := payload.Value("native_text_v1").(*jsonx.Object)
	if automation := native.Value("automation"); jsonx.Truthy(automation) {
		object, _ := automation.(*jsonx.Object)
		return object
	}
	return nil
}

// claimAPITarget binds an API request ID to a single session and writes target settings into sessions.model_config.api_settings.
// Conflicting admissions (or retired rows when ClientKey is set) fail with admission_conflict.
func claimAPITarget(ctx context.Context, tx *sql.Tx, in authority.Input) error {
	settings, err := authority.StoredObject(in.Target.Settings)
	if err != nil {
		return err
	}
	tables := []string{"admissions"}
	if in.Target.ClientKey {
		tables = append(tables, "retired_admissions")
	}
	for _, table := range tables {
		var one int
		err := tx.QueryRowContext(ctx, `SELECT 1 FROM `+table+` WHERE principal_id = ? AND request_id = ? AND session_id <> ? LIMIT 1`,
			string(in.Principal), in.Request, in.Session).Scan(&one)
		switch {
		case err == nil:
			return fault.Refuse(fault.ReasonAdmissionConflict, "request_id", "request ID is already assigned to another session")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET model_config = json_set(CASE WHEN json_valid(model_config) THEN model_config ELSE '{}' END,
		'$.api_settings', json(?)) WHERE id = ?`, settings, in.Session)
	return err
}

// rewriteIn applies a /retry transcript rewrite within the admission transaction and returns the target session ID.
// Refusals, context errors, and storage errors not in rewriteRefusedBy pass through directly; other errors wrap in RetryRewriteRefused.
func (s *store) rewriteIn(ctx context.Context, tx *sql.Tx, rewrite authority.TranscriptRewrite) (string, error) {
	var session string
	var err error
	switch r := rewrite.(type) {
	case authority.CarrierRewind:
		session, err = r.Session, s.rewindCarrier(ctx, tx, r)
	case *authority.CarrierRewind:
		session, err = r.Session, s.rewindCarrier(ctx, tx, *r)
	case authority.ActiveReplace:
		session, err = r.Session, s.replaceActive(ctx, tx, r)
	case *authority.ActiveReplace:
		session, err = r.Session, s.replaceActive(ctx, tx, *r)
	}
	if err == nil {
		return session, nil
	}
	var problem *sqlite.Error
	if _, refused := fault.Refused(err); refused || errors.As(err, &problem) && !rewriteRefusedBy(problem) || ctx.Err() != nil {
		return "", err
	}
	return "", &authority.RetryRewriteRefused{Session: session, Err: err}
}

// rewriteRefusedBy reports whether err is a SQLite constraint or binding error caused by the rewrite payload rather than DB state.
func rewriteRefusedBy(problem *sqlite.Error) bool {
	switch problem.Code() & 0xff {
	case sqlite3.SQLITE_INTERNAL, sqlite3.SQLITE_NOTFOUND, sqlite3.SQLITE_TOOBIG, sqlite3.SQLITE_CONSTRAINT, sqlite3.SQLITE_MISMATCH,
		sqlite3.SQLITE_MISUSE, sqlite3.SQLITE_RANGE:
		return true
	}
	return false
}

// rewindCarrier rewinds the session transcript to the target user message while preserving its summary handoff as a hidden model-only row.
// It verifies that active message IDs match r.Active and that the message content matches r.Content.
func (s *store) rewindCarrier(ctx context.Context, tx *sql.Tx, r authority.CarrierRewind) error {
	if err := s.ledgerGuards(ctx, tx, r.Session); err != nil {
		return err
	}
	if err := sameActive(ctx, tx, r.Session, r.Active); err != nil {
		return err
	}
	var session string
	var active int
	err := tx.QueryRowContext(ctx, `SELECT session_id, active FROM messages WHERE id = ?`, r.Row).Scan(&session, &active)
	switch {
	case errors.Is(err, sql.ErrNoRows) || err == nil && session != r.Session:
		return &fault.RewindRefused{Session: r.Session, Reason: fault.RewindTargetUnidentified}
	case err != nil:
		return err
	case active == 0:
		return &fault.RewindRefused{Session: r.Session, Reason: fault.RewindTargetChanged}
	}
	target, err := one(ctx, tx, r.Row)
	if err != nil {
		return err
	}
	if target.GetRole() != sessionsv1.Role_ROLE_USER {
		return errors.New("target message is not a user message, so the conversation cannot rewind to it")
	}
	said := ""
	if live := contexts.Unwrap(target); live != nil {
		// Compare against the original user text when a pre_llm_call hook withheld the message.
		said = strings.TrimSpace(cmp.Or(live.GetWithheld(), contexts.Text(live)))
	}
	if said != strings.TrimSpace(r.Content) {
		return &fault.RewindRefused{Session: r.Session, Reason: fault.RewindTargetChanged}
	}
	handoff := ""
	if contexts.IsSummary(target) {
		handoff = contexts.HandoffOnly(contexts.Text(target))
	}
	if handoff == "" {
		return errors.New("target message does not contain an earlier conversation summary to preserve")
	}
	// Rewind the target message and all following rows (active by ID, compacted/rewound copies by slot).
	if _, err := takeBack(ctx, tx, r.Session, r.Row, r.Row); err != nil {
		return err
	}
	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: handoff, Summary: true, ModelOnly: true, Display: "hidden",
		Time: target.GetTime(), DataUse: slices.Clone(target.GetDataUse())}
	if err := insert(ctx, tx, r.Session, kept); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET rewind_count = rewind_count + 1 WHERE id = ?`, r.Session); err != nil {
		return err
	}
	// Preserve session notes placed after the rewound messages by moving them after the last remaining message.
	if _, err := tx.ExecContext(ctx, `UPDATE session_notes SET after_id = ? WHERE session_id = ? AND after_id >= ?`, r.Row-1, r.Session,
		r.Row); err != nil {
		return err
	}
	return recount(ctx, tx, r.Session)
}

// replaceActive replaces all active messages in the session with r.Messages when the active IDs match r.Active.
// Inactive compacted/pruned rows and session notes remain in place.
func (s *store) replaceActive(ctx context.Context, tx *sql.Tx, r authority.ActiveReplace) error {
	if err := s.ledgerGuards(ctx, tx, r.Session); err != nil {
		return err
	}
	if err := sameActive(ctx, tx, r.Session, r.Active); err != nil {
		return err
	}
	var from sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MIN(id) FROM messages WHERE session_id = ? AND active = 1`, r.Session).Scan(&from); err != nil {
		return err
	}
	if from.Valid {
		if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE session_id = ? AND active = 1`, r.Session); err != nil {
			return err
		}
		if err := keepNotes(ctx, tx, r.Session, from.Int64); err != nil {
			return err
		}
		if err := reslotLost(ctx, tx, r.Session); err != nil {
			return err
		}
	}
	for _, m := range r.Messages {
		if m == nil {
			return errors.New("replacement transcript contains a nil message")
		}
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Compacted, copied.Removed = false, false
		if err := insert(ctx, tx, r.Session, copied); err != nil {
			return err
		}
	}
	return recount(ctx, tx, r.Session)
}

// ledgerGuards verifies that the session can accept a transcript rewrite: it must exist, have no active
// compression lock, no active turn lease, not be closed by compression (with non-null ended_at), and pass ownership checks.
func (s *store) ledgerGuards(ctx context.Context, tx *sql.Tx, session string) error {
	var reason sql.NullString
	var conversation string
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN ended_at IS NOT NULL THEN end_reason END, COALESCE(NULLIF(conversation_id, ''), id)
		FROM sessions WHERE id = ?`, session).Scan(&reason, &conversation)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return sessions.ErrNotFound
	case err != nil:
		return err
	}
	live, err := s.liveHold(ctx, tx, "compression_locks", "session_id", session)
	if err != nil {
		return err
	}
	if live {
		return fault.CompressionInProgress(session)
	}
	if live, err = s.liveHold(ctx, tx, "session_turn_leases", "conversation_id", conversation); err != nil {
		return err
	}
	if live {
		return fault.TurnLeaseLost(session, "A turn is running in session "+session+", so nothing was changed. Try again once it finishes.")
	}
	if reason.String == sessions.EndCompression {
		tip, err := tipOn(ctx, tx, session)
		if err != nil {
			return err
		}
		return &fault.CompressionClosed{Session: session, Tip: tip}
	}
	return s.check(ctx, tx, session, false)
}

// sameActive fails with fault.RewindHistoryChanged unless active message IDs in session match want in order.
func sameActive(ctx context.Context, tx *sql.Tx, session string, want []int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND active = 1 ORDER BY id`, session)
	if err != nil {
		return err
	}
	ids, err := collectIDs(rows)
	if err != nil {
		return err
	}
	if !slices.Equal(ids, want) {
		return &fault.RewindRefused{Session: session, Reason: fault.RewindHistoryChanged}
	}
	return nil
}

// ledgerChain returns session and its compression continuation chain in oldest-first order.
// Missing sessions fail with not_found; cycles or chains exceeding ledgerChainCap fail with admission_conflict.
func ledgerChain(ctx context.Context, q querier, session string) ([]string, error) {
	if _, _, err := runtimeOf(ctx, q, session); err != nil {
		return nil, err
	}
	chain := []string{session}
	for range ledgerChainCap {
		child, err := compressionStep(ctx, q, chain[len(chain)-1])
		switch {
		case err != nil:
			return nil, err
		case child == "":
			return chain, nil
		case slices.Contains(chain, child):
			return nil, fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "session compression chain contains a cycle")
		}
		chain = append(chain, child)
	}
	return nil, fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "session compression chain exceeds maximum length")
}

// ledgerBoundary writes or updates a failed-turn boundary message on the newest continuation of the
// routed session, returning the written session ID or "" if no boundary was written.
// If forced is false, a boundary is written only when the active non-system tail is an open turn (user
// message or assistant message with tool calls). If forced is true and after is set with a trailing
// failed_turn boundary above after, that boundary is updated in place instead of inserting a second one.
func ledgerBoundary(ctx context.Context, tx *sql.Tx, row ledgerRow, notice string, forced bool, after *int64, display any) (string, error) {
	start, err := physicalTarget(ctx, tx, row.Session)
	if err != nil {
		return "", err
	}
	chain, err := ledgerChain(ctx, tx, start)
	if err != nil {
		return "", err
	}
	target := chain[len(chain)-1]
	var role string
	var calls, kind sql.NullString
	var id int64
	err = tx.QueryRowContext(ctx, `SELECT role, tool_calls, id, display_kind FROM messages WHERE session_id = ? AND active = 1
		AND role NOT IN ('session_meta', 'system') ORDER BY id DESC LIMIT 1`, target).Scan(&role, &calls, &id, &kind)
	tail := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	metadata, err := boundaryDisplay(display)
	if err != nil {
		return "", err
	}
	if forced && after != nil && tail && role == "assistant" && kind.String == ledgerFailedTurn && id > *after {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET content = ?, display_metadata = ? WHERE id = ?`, notice, metadata, id)
		return target, err
	}
	open := tail && (role == "user" || role == "assistant" && calls.Valid && calls.String != "" && calls.String != "[]")
	if !forced && !open {
		return "", nil
	}
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: notice, Display: ledgerFailedTurn}
	if err := insert(ctx, tx, target, m); err != nil {
		return "", err
	}
	if metadata != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET display_metadata = ? WHERE id = ?`, metadata, m.GetId()); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at = MAX(COALESCE(last_activity_at, 0), ?) WHERE id = ?`, now(),
		target); err != nil {
		return "", err
	}
	return target, recount(ctx, tx, target)
}

// boundaryDisplay encodes boundary display metadata as JSON, returning nil for falsy or non-object values.
func boundaryDisplay(display any) (any, error) {
	if !jsonx.Truthy(display) {
		return nil, nil
	}
	if text, ok := display.(string); ok {
		value, err := jsonx.DecodeLoose([]byte(text))
		if err != nil {
			return nil, nil
		}
		display = value
	}
	if jsonx.KindOf(display) != jsonx.KindDict {
		return nil, nil
	}
	text, err := authority.StoredObject(display)
	if err != nil {
		return nil, err
	}
	return text, nil
}

// ledgerResult encodes a turn result as compacted canonical UTF-8 JSON for storage, anchored to the
// input payload's text field. Non-object results fail with invalid_params.
func ledgerResult(result any, payload string) (string, error) {
	object, err := resultObject(result)
	if err != nil {
		return "", err
	}
	var said any
	if input, err := storedPayload(payload); err == nil {
		said = input.Value("text")
	}
	stored, err := authority.CanonicalObject(encodeResult(compactResult(object, said)))
	if err != nil {
		return "", err
	}
	return authority.StoredText(stored), nil
}

// resultObject normalizes a turn result (JSON object or list of key-value pairs) into a JSON object,
// matching Python dict() semantics, or fails with invalid_params.
func resultObject(result any) (*jsonx.Object, error) {
	refused := fault.Refuse(fault.ReasonInvalidParams, "result", "turn result is not a JSON object or list of key-value pairs")
	data, err := authority.Canonical(result)
	if err != nil {
		return nil, refused
	}
	value, err := jsonx.DecodeLoose(data)
	if err != nil {
		return nil, refused
	}
	if object, ok := value.(*jsonx.Object); ok {
		return object, nil
	}
	items, ok := value.([]any)
	if !ok {
		return nil, refused
	}
	var keys, values []any
	for _, item := range items {
		key, kept, ok := resultPair(item)
		if !ok {
			return nil, refused
		}
		if kind := jsonx.KindOf(key); kind == jsonx.KindList || kind == jsonx.KindDict {
			return nil, refused
		}
		if at := slices.IndexFunc(keys, func(earlier any) bool { return jsonx.Equal(earlier, key) }); at >= 0 {
			values[at] = kept
			continue
		}
		keys, values = append(keys, key), append(values, kept)
	}
	texts, nulls := 0, 0
	for _, key := range keys {
		switch jsonx.KindOf(key) {
		case jsonx.KindStr:
			texts++
		case jsonx.KindNone:
			nulls++
		}
	}
	if len(keys) > 1 && (texts > 0 && texts < len(keys) || nulls > 0) {
		return nil, refused
	}
	out := jsonx.NewObject()
	for i, key := range keys {
		name, text := key.(string)
		if !text {
			written, err := jsonx.Dumps(key, jsonx.Style{Compact: true})
			if err != nil {
				return nil, refused
			}
			name = string(written)
		}
		out.Set(name, values[i])
	}
	return out, nil
}

// resultPair extracts a (key, value) pair from a 2-element list, 2-character string, or 2-key object.
func resultPair(item any) (any, any, bool) {
	switch v := item.(type) {
	case []any:
		if len(v) == 2 {
			return v[0], v[1], true
		}
	case string:
		if chars := resultChars(v); len(chars) == 2 {
			return chars[0], chars[1], true
		}
	case *jsonx.Object:
		if keys := v.Keys(); len(keys) == 2 {
			return keys[0], keys[1], true
		}
	}
	return nil, nil, false
}

// resultChars splits text into Python characters, keeping 3-byte WTF-8 lone surrogates from DecodeLoose intact.
func resultChars(text string) []string {
	var out []string
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		if r == utf8.RuneError && n == 1 && i+3 <= len(text) && text[i] == 0xed && text[i+1] >= 0xa0 && text[i+1] <= 0xbf &&
			text[i+2] >= 0x80 && text[i+2] <= 0xbf {
			n = 3
		}
		out = append(out, text[i:i+n])
		i += n
	}
	return out
}

// compactResult trims pre-turn history and redundant tool definitions from a turn result while keeping
// the current turn suffix, any distinct user row, and compressed result messages intact.
func compactResult(result *jsonx.Object, said any) *jsonx.Object {
	out := result.Clone()
	inner, ok := out.Value("result").(*jsonx.Object)
	if !ok {
		return out
	}
	value := inner.Clone()
	value.Delete("tools")
	messages, ok := value.Value("messages").([]any)
	if ok && !jsonx.Truthy(value.Value("_compressed")) && !jsonx.Truthy(value.Value("_messages_are_turn_suffix")) {
		index, named := value.Value("current_turn_user_idx").(int64)
		anchor := int(index)
		if !named || index < 0 || index >= int64(len(messages)) || roleOf(messages[index]) != "user" {
			anchor = reanchor(messages, said)
		}
		value.Set("messages", slices.Clone(messages[anchor+1:]))
		if anchor >= 0 {
			if user, ok := messages[anchor].(*jsonx.Object); ok && jsonx.Truthy(user.Value("api_content")) {
				kept := jsonx.NewObject()
				for _, key := range []string{"role", "content", "api_content"} {
					if v, ok := user.Get(key); ok {
						kept.Set(key, v)
					}
				}
				value.Set("_turn_user_row", kept)
			}
		}
		// Turn recovery notes are subsequent user rows in the same turn and do not start a new turn.
		value.Set("_messages_are_turn_suffix", true)
		value.Delete("current_turn_user_idx")
	}
	out.Set("result", value)
	return out
}

// roleOf returns the message role string, or "" if message is not an object with a string role.
func roleOf(message any) string {
	object, _ := message.(*jsonx.Object)
	role, _ := object.Value("role").(string)
	return role
}

// reanchor locates the current turn's user message in messages by matching said (or falling back to
// the last non-steer, non-handoff user message), returning -1 if none qualifies.
func reanchor(messages []any, said any) int {
	fallback := -1
	for i := len(messages) - 1; i >= 0; i-- {
		m, ok := messages[i].(*jsonx.Object)
		if !ok || roleOf(m) != "user" {
			continue
		}
		kind, _ := m.Value("display_kind").(string)
		if kind == "steer" {
			continue
		}
		if jsonx.Equal(m.Value("content"), said) {
			return i
		}
		live, ok := userTurn(m, kind)
		if !ok {
			continue
		}
		if jsonx.Equal(live, said) {
			return i
		}
		if fallback < 0 {
			fallback = i
		}
	}
	return fallback
}

// userTurn extracts the user text from a non-display user message, returning false for internal messages or bare handoffs.
func userTurn(m *jsonx.Object, kind string) (any, bool) {
	if kind != "" {
		return nil, false
	}
	content := m.Value("content")
	text, ok := content.(string)
	if !ok {
		return content, true
	}
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Summary: jsonx.Truthy(m.Value("_compressed_summary"))}
	live := contexts.Unwrap(carrier)
	if live == nil {
		return nil, false
	}
	return strings.TrimSpace(contexts.Text(live)), true
}

// encodeResult deduplicates final_response against the trailing assistant message content using _stored metadata.
func encodeResult(result *jsonx.Object) *jsonx.Object {
	if stored, ok := result.Get("_stored"); ok {
		out := result.Clone()
		out.Set("_stored", jsonx.NewObject("v", int64(1), "raw", stored))
		return out
	}
	value, ok := result.Value("result").(*jsonx.Object)
	if !ok {
		return result
	}
	messages, ok := value.Value("messages").([]any)
	if !ok {
		return result
	}
	reply, _ := value.Value("final_response").(string)
	last := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if roleOf(messages[i]) == "assistant" {
			last = i
			break
		}
	}
	if reply == "" || last < 0 {
		return result
	}
	message := messages[last].(*jsonx.Object)
	if content, _ := message.Value("content").(string); content != reply {
		return result
	}
	cleared := message.Clone()
	cleared.Set("content", nil)
	copied := slices.Clone(messages)
	copied[last] = cleared
	inner := value.Clone()
	inner.Set("messages", copied)
	out := result.Clone()
	out.Set("result", inner)
	out.Set("_stored", jsonx.NewObject("v", int64(1), "reply_ref", int64(last)))
	return out
}

// loadResult decodes a stored result JSON string and reverses any _stored envelope encoding.
// Non-object values fail with storage_unavailable.
func loadResult(text string) (*jsonx.Object, error) {
	value, err := jsonx.DecodeLoose([]byte(text))
	result, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "result_json", "stored input result is not a JSON object")
	}
	envelope, ok := result.Value("_stored").(*jsonx.Object)
	if !ok {
		return result, nil
	}
	keys := slices.Sorted(slices.Values(envelope.Keys()))
	if version, ok := envelope.Value("v").(int64); !ok || version != 1 {
		return result, nil
	}
	if slices.Equal(keys, []string{"raw", "v"}) {
		result.Set("_stored", envelope.Value("raw"))
		return result, nil
	}
	inner, _ := result.Value("result").(*jsonx.Object)
	messages, _ := inner.Value("messages").([]any)
	ref, isRef := envelope.Value("reply_ref").(int64)
	reply, isReply := inner.Value("final_response").(string)
	if !slices.Equal(keys, []string{"reply_ref", "v"}) || !isRef || messages == nil || ref < 0 || ref >= int64(len(messages)) || !isReply {
		return result, nil
	}
	message, ok := messages[ref].(*jsonx.Object)
	if !ok || roleOf(message) != "assistant" {
		return result, nil
	}
	if content, held := message.Get("content"); !held || content != nil {
		return result, nil
	}
	restored := jsonx.NewObject()
	for _, key := range message.Keys() {
		if key == "content" {
			restored.Set(key, reply)
			continue
		}
		restored.Set(key, message.Value(key))
	}
	messages[ref] = restored
	result.Delete("_stored")
	return result, nil
}
