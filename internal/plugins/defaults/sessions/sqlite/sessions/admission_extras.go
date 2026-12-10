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

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The steps the admission ledger runs inside the writes of other verbs: the extras an admission write runs before its insert (the queued
// input it replaces or supersedes, the target claim of an API turn, the /retry rewrite of the transcript, the member check of a hosted
// room and the queued completion it folds in), the boundary that closes a turn its settlement or resolution ends without its own last
// word, and the codec of the result a settled input keeps

const (
	// ledgerFailedTurn is the display kind of the boundary that closes a turn which ended without its own last word. A client draws the
	// row as a notice from icebath, and the model reads it as the end of the turn
	ledgerFailedTurn = "failed_turn"
	// ledgerHedged is the boundary text for a turn whose effects nobody knows
	ledgerHedged = "This turn did not finish. Some of its actions may already have run, so check what they did before you send it again."
	// ledgerChainCap bounds the walk from a session to the newest session along its line of summaries
	ledgerChainCap = 100
	// ledgerFolded is the text a queued completion keeps once a later input folds it in, because its output rides that input
	ledgerFolded = "[folded into a later completion batch]"
)

// admissionExtras returns the checks an admission write runs after its queue cap and its gate and before its insert, in the order the
// contract fixes: the queued input the input replaces, the queued input it supersedes, the target claim of an API turn, the /retry
// rewrite of the transcript, the member check of a hosted room and the queued completion it folds in. held collects the release of the
// member check, which runs once the write ended, and touched collects the sessions whose record or transcript a check wrote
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
			// The member check shares the snapshot of this write, so a revocation can't land between the check and the commit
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

// supersedeQueued cancels the queued input on the session that a new input takes the place of, inside the write that admits the new one.
// An input that is no longer queued on the session ran or settled first, so the new input is refused as stale_generation for field
func supersedeQueued(ctx context.Context, tx *sql.Tx, admission, session, field string) error {
	moved, err := tx.ExecContext(ctx, `UPDATE admissions SET status = 'terminal', outcome = ?, settled_at = ? WHERE admission_id = ? AND session_id = ?
		AND status = 'queued'`, string(authority.OutcomeCancelled), now(), admission, session)
	if err != nil {
		return err
	}
	if n, err := moved.RowsAffected(); err != nil || n == 1 {
		return err
	}
	return fault.Refuse(fault.ReasonStaleGeneration, field, "the queued input left the queue of the session before this input came")
}

// foldQueued folds the queued completion into the input being admitted. The completion must still be queued on the session with no
// queued input after it but those the fold skips, else the input is refused as stale_generation. The completion is cancelled, its text
// becomes the folded marker, and its automation record drops its identities, which ride the new input in their place
func foldQueued(ctx context.Context, tx *sql.Tx, fold authority.QueuedFold, session string) error {
	stale := fault.Refuse(fault.ReasonStaleGeneration, "fold", "the completion to fold in is no longer the last input queued for the session")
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

// automationOf returns the automation record a payload carries: local_automation_v1, else the automation of native_text_v1, and nil
// when it carries neither as a JSON object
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

// claimAPITarget spends the request id of an API turn on its session, inside the admission write. One request id of an API client names
// one session: a row of the same sender that carries the request id for another session refuses the input as admission_conflict, and so
// does a retired row of the sender when the request id is the client's own key. The settings of the target go into the model config of
// the session under api_settings in the same write, for the later turns the session runs without a payload of their own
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
			return fault.Refuse(fault.ReasonAdmissionConflict, "request_id", "this request id already names another session")
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET model_config = json_set(CASE WHEN json_valid(model_config) THEN model_config ELSE '{}' END,
		'$.api_settings', json(?)) WHERE id = ?`, settings, in.Session)
	return err
}

// rewriteIn runs the /retry rewrite of the transcript inside the admission write and returns the session it rewrote. A refusal and a
// failure of the database that rewriteRefusedBy does not name come back as they are, and any other failure of the rewrite is a
// *authority.RetryRewriteRefused, so the input is refused and nothing is written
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

// rewriteRefusedBy reports whether SQLite refused a statement of the rewrite for what the statement wrote and not for the state of the
// database: a constraint, a mismatched type, a value too big, a misused or out of range binding, or an internal error. Upstream's
// _retry_rewrite lets only Python's OperationalError through, which SQLite's contention and file errors raise, and refuses the others as
// the rewrite's own. A damaged file goes through as well, so the store latches the damage
func rewriteRefusedBy(problem *sqlite.Error) bool {
	switch problem.Code() & 0xff {
	case sqlite3.SQLITE_INTERNAL, sqlite3.SQLITE_NOTFOUND, sqlite3.SQLITE_TOOBIG, sqlite3.SQLITE_CONSTRAINT, sqlite3.SQLITE_MISMATCH,
		sqlite3.SQLITE_MISUSE, sqlite3.SQLITE_RANGE:
		return true
	}
	return false
}

// rewindCarrier rewinds the transcript of the session to the message a /retry sends again and keeps the summary handoff that message
// carries, as a hidden row the model reads with the message's data use. It applies only while the active message ids are still the ones the
// caller planned with, the message is an active user message that carries a summary handoff, and what it says besides the handoff is still
// the text given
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
		return errors.New("The message to send again is not one the user sent, so the conversation can't go back to it.")
	}
	said := ""
	if live := contexts.Unwrap(target); live != nil {
		// A retry sends what the user typed of a message a pre_llm_call hook withheld, never its stand-in text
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
		return errors.New("The message to send again carries no summary of the earlier conversation to keep.")
	}
	// The message and every later row go the way a rewind takes them back: the active rows by id, and the folded rows, with the twins and
	// the copies a compaction made, by place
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
	// The notices shown after the messages taken back stay, placed after the last message kept
	if _, err := tx.ExecContext(ctx, `UPDATE session_notes SET after_id = ? WHERE session_id = ? AND after_id >= ?`, r.Row-1, r.Session,
		r.Row); err != nil {
		return err
	}
	return recount(ctx, tx, r.Session)
}

// replaceActive replaces the active messages of the transcript of the session with the messages given, while the active message ids are
// still the ones the caller planned with, the way a live replace does (upstream replace_messages_in_transaction with active_only): the
// active rows are deleted and the rows a compaction or a prune folded stay, the notices shown after the deleted rows stay where they were
// shown, a message whose first row went keeps one place, and the messages given are stored as active rows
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
			return errors.New("A message of the transcript to write in place of the active one is missing.")
		}
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Compacted, copied.Removed = false, false
		if err := insert(ctx, tx, r.Session, copied); err != nil {
			return err
		}
	}
	return recount(ctx, tx, r.Session)
}

// ledgerGuards refuses a rewrite of the transcript of the session while it can't take one, in the order of upstream's
// _check_transcript_write_guards: a missing session (sessions.ErrNotFound), a live summary lock on the session, a live turn lease on its
// conversation, a session a summary ended (*fault.CompressionClosed, with the tip of its compression chain), and last a session another
// live process runs. A lock or a lease that expired, or whose holder process ended, is deleted in the same write. A summary ended the
// session only when it has an end time with that reason, as upstream's _ended_by_compression reads it. None of these is a refusal, so
// rewriteIn hands each back as a *authority.RetryRewriteRefused, as upstream's _retry_rewrite does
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

// sameActive refuses with fault.RewindHistoryChanged unless the active message ids of the session, in order, are the ones given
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

// ledgerChain returns the session and every session that took over its conversation after a summary, oldest first, one compressionStep
// at a time. A missing session is not_found, and a line that leads back into itself or runs past ledgerChainCap is admission_conflict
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
			return nil, fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "the line of summaries of the session leads back into itself")
		}
		chain = append(chain, child)
	}
	return nil, fault.Refuse(fault.ReasonAdmissionConflict, "session_id", "the line of summaries of the session is longer than icebath follows")
}

// ledgerBoundary closes the turn of the input the way a failed turn is closed, inside the write that settles or resolves it, on the
// current transcript: the newest session along the line of summaries from the session the conversation of the input routes to now. It
// returns the session it wrote, and an empty string when it wrote nothing.
//
// The tail is the newest active message that is not a session marker or a system message. A tail that the user sent, and an assistant
// tail with tool calls that got no result, leave the turn open, and its input would join the request of the next turn. With forced
// unset, an open tail gets the boundary with the notice and a closed tail or no tail gets nothing. With forced set, the boundary is
// written also on a closed tail, because the transcript must say why the turn ended; when after is set and the tail is a failed-turn
// boundary above that transcript mark, the boundary belongs to this turn, and its text and display metadata take the notice and display
// in place of a second boundary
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

// boundaryDisplay returns the display metadata of a boundary as its column keeps it, the way upstream's _encode_display_metadata writes
// it: none for a value Python reads as false, text is read as the JSON it holds, and a value that is no JSON object then is none too, so
// display metadata that can't be drawn never fails the settlement that writes the boundary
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

// ledgerResult returns the text a settled input stores of its result: the result kept to what a replay and the accounting read, with
// the reply stored once, as canonical JSON in valid UTF-8. payload is the stored payload of the input, whose text anchors the messages
// of the turn. The result is read as an object by resultObject, which refuses any other value as invalid_params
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

// resultObject returns the result a settlement or a resolution stores, as a JSON object. An object is returned as it is. A list is read
// the way Python's dict() reads one, which the upstream store applies to every result it keeps: each item is one pair of a key and its
// value, written as a list of two values, a text of two characters or an object with two keys, and a later pair whose key equals an
// earlier key replaces the value in the place the earlier key holds, so the empty list is the empty object. Keys compare the way Python
// compares them, so true, 1 and 1.0 are one key, and a key that is not a text is written the way JSON writes its value. Every other
// value, an item that is not a pair, a key that is a list or an object, and keys that can't be sorted together (a text beside a key that
// is not a text, or null beside any other key) are refused as invalid_params
func resultObject(result any) (*jsonx.Object, error) {
	refused := fault.Refuse(fault.ReasonInvalidParams, "result", "the result of a turn is not a JSON object or a list of key and value pairs")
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

// resultPair returns the key and the value of one item of a result list read as a pair, the way Python iterates the item: a list of two
// values gives them in order, a text of two characters gives each character, and an object with two keys gives its two keys. Any other
// item is no pair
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

// resultChars splits a text that jsonx.DecodeLoose read into its Python characters: each UTF-8 character, and each lone surrogate in the
// three bytes UTF-8 would use for it, the form DecodeLoose gives a lone surrogate and a byte that is not UTF-8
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

// compactResult keeps of a result what a replay and the accounting read, and never the history before the turn. The messages of an
// agent result run from the start of the session, so they are cut to the ones after the user message of this turn, which the turn index
// names or the text of the input finds, and the user row the model saw is kept apart when it differs from the text. A result made by a
// summary keeps its messages, because they are the only record of the history the summary rewrote. The tool list goes too: it is the
// same for every turn and no reader of a stored result uses it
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
		// The recovery notes of the turn are later user rows of the same turn, and no reader takes a new turn from them
		value.Set("_messages_are_turn_suffix", true)
		value.Delete("current_turn_user_idx")
	}
	out.Set("result", value)
	return out
}

// roleOf returns the role of a message of a result, empty for a value that is not a message
func roleOf(message any) string {
	object, _ := message.(*jsonx.Object)
	role, _ := object.Value("role").(string)
	return role
}

// reanchor finds the user message of this turn in the messages of a result, after a summary rebuilt them: the last user message whose
// text is the text of the input, else the last message the user wrote. A passed input started no turn, and a summary handoff is never
// the turn, so neither is taken. It returns -1 when no message is the user's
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

// userTurn returns what the user wrote in a user message of a result, and false for a message icebath wrote: one with a display kind,
// or a summary handoff with nothing of the user beside it. A message that carries a summary handoff and the user's text gives the text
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

// encodeResult stores the reply of a result once. When the last assistant message of the turn is exactly final_response, its content is
// stored as null and the result gets _stored {"v": 1, "reply_ref": <the index of that message>}, so a retirement that drops the
// messages keeps the reply. A result that already has _stored keeps it escaped as {"v": 1, "raw": <the value>}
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

// loadResult reads a stored result back: the envelope encodeResult wrote is opened again, with the reply put back into its message or
// the escaped value put back, and any other stored result is returned as stored. A stored result that is not a JSON object is refused as
// storage_unavailable
func loadResult(text string) (*jsonx.Object, error) {
	value, err := jsonx.DecodeLoose([]byte(text))
	result, ok := value.(*jsonx.Object)
	if err != nil || !ok {
		return nil, fault.Refuse(fault.ReasonStorageUnavailable, "result_json", "the stored result of an input is not a JSON object")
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
