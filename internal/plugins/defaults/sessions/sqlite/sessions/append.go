package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

func (s *store) Append(ctx context.Context, id string, list ...*sessionsv1.Message) error {
	if len(list) == 0 {
		return nil
	}
	// Validate every message before touching the store (upstream NewMessage).
	for _, m := range list {
		if err := storable(m); err != nil {
			return err
		}
	}
	// Restore caller fields on rollback or retry so failed writes leave no generated id, time, or uid behind.
	given := asGiven(list)
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		given()
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		_, err := s.appendTx(ctx, tx, id, list, appendRules{direct: true, reasoned: true})
		return err
	})
	if err != nil {
		given()
		return err
	}
	s.changed(id)
	return nil
}

func (s *store) AppendBatch(ctx context.Context, id string, chunk int, messages []*sessionsv1.Message) ([]sessions.Outcome, error) {
	if len(messages) == 0 {
		return nil, nil
	}
	if slices.Contains(messages, nil) {
		refused := fault.Refuse(fault.ReasonInvalidParams, "messages", "Batch contains a nil message, so nothing was stored.")
		return nil, &sessions.BatchError{Err: refused}
	}
	// Validate every message before committing any chunk or mutating message fields (upstream NewMessage).
	for _, m := range messages {
		if err := storable(m); err != nil {
			return nil, &sessions.BatchError{Err: err}
		}
	}
	// Assign message UIDs, tool-call UIDs, and paired tool-result UIDs up front so retries and partial failures preserve the same UIDs.
	// Messages referencing existing rows adopt their row UIDs, and restored messages preserve un-UIDed calls for row matching.
	for i, m := range messages {
		if m.GetId() == 0 && m.GetVersion() == "" && !m.GetRestored() {
			if m.Uid == "" {
				m.Uid = strs.Random(16)
			}
			stampCalls(m)
			batchPair(messages[:i], m)
		}
	}
	size := len(messages)
	if chunk > 0 && chunk < size {
		size = chunk
	}
	var done []sessions.Outcome
	for part := range slices.Chunk(messages, size) {
		outcomes, err := s.appendChunk(ctx, id, part)
		if err != nil {
			return nil, &sessions.BatchError{Done: done, Err: err}
		}
		done = append(done, outcomes...)
	}
	return done, nil
}

// appendChunk writes one batch chunk in a single transaction and returns per-message outcomes.
// It fails with *Elsewhere if another process owns the session, sessions.ErrNotFound if missing,
// and *fault.CompressionClosed if closed by compaction; non-direct appends do not update activity timestamps.
func (s *store) appendChunk(ctx context.Context, id string, list []*sessionsv1.Message) ([]sessions.Outcome, error) {
	var done []rowOutcome
	// Restore caller fields on failure or retry so rolled-back writes leave no generated id, time, or version.
	given := asGiven(list)
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		given()
		done = nil
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		_, err := s.appendTx(ctx, tx, id, list, appendRules{done: &done})
		return err
	})
	if err != nil {
		given()
		return nil, err
	}
	out := make([]sessions.Outcome, len(done))
	changed := false
	for i, o := range done {
		out[i] = o.Outcome
		changed = changed || o.wrote || o.Disposition == sessions.BatchAppended
	}
	if changed {
		s.changed(id)
	}
	return out, nil
}

// batchPair pairs a batch tool result lacking a call UID with its matching prior tool call in the same batch,
// mirroring pairCall's spelling match. It stops at a user message, a row-referenced message, or a restored message.
func batchPair(before []*sessionsv1.Message, m *sessionsv1.Message) {
	wanted := callSpellings(m.GetToolCallId())
	if m.GetRole() != sessionsv1.Role_ROLE_TOOL || m.GetToolCallUid() != "" || len(wanted) == 0 {
		return
	}
	for _, prior := range slices.Backward(before) {
		if prior.GetRole() == sessionsv1.Role_ROLE_USER || prior.GetId() != 0 || prior.GetVersion() != "" || prior.GetRestored() {
			return
		}
		if prior.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			continue
		}
		if uid, named := answeringCall(prior.GetToolCalls(), wanted); named {
			m.ToolCallUid = uid
			return
		}
	}
}

// appendRules configures a transcript append transaction.
type appendRules struct {
	// holder is the turn lease holder required for the write, or empty when no lease is required.
	holder string
	// ttl renews an expired lease held by holder in seconds, defaulting to workers.LeaseTTL when zero.
	ttl float64
	// direct marks store.Append: reopens uncontinued compaction-ended sessions, inserts every message as new, clears other end markers,
	// and stamps last_activity_at. Worker and batch appends reject compaction-ended sessions, repair or adopt referenced rows, and update
	// activity via session.activity.
	direct bool
	// reasoned preserves reasoning fields on non-assistant messages (used by Append and worker appends).
	reasoned bool
	// done optionally receives per-message outcomes in input order.
	done *[]rowOutcome
}

// keep records a message outcome when rules.done is provided.
func (r appendRules) keep(o rowOutcome) {
	if r.done != nil {
		*r.done = append(*r.done, o)
	}
}

// appendTx appends messages to a session inside the caller's transaction and returns the inserted row count.
// When holder is set, it verifies or renews the conversation's turn lease. Compaction-ended sessions fail with
// *fault.CompressionClosed unless direct is true and the session is an unlocked tip that can be reopened.
func (s *store) appendTx(ctx context.Context, tx *sql.Tx, id string, list []*sessionsv1.Message, rules appendRules) (int, error) {
	if rules.holder != "" {
		if err := holdsTurn(ctx, tx, id, rules.holder, rules.ttl); err != nil {
			return 0, err
		}
	}
	// A session is compression-ended only when both ended_at is set and end_reason matches EndCompression.
	var reason sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN ended_at IS NOT NULL THEN end_reason END FROM sessions WHERE id = ?`, id).Scan(&reason)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, sessions.ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if reason.String == sessions.EndCompression {
		tip, err := tipOn(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		reopened := false
		if rules.direct && tip == id {
			if reopened, err = s.reopenOrphan(ctx, tx, id, ""); err != nil {
				return 0, err
			}
		}
		if !reopened {
			return 0, &fault.CompressionClosed{Session: id, Tip: tip}
		}
	}
	stored, calls, recounted := 0, 0, false
	for _, m := range list {
		if !rules.direct {
			out, named, err := mendRow(ctx, tx, id, m)
			if err != nil {
				return 0, err
			}
			if named {
				recounted = recounted || out.calls
				rules.keep(out)
				continue
			}
		}
		put := insert
		if rules.reasoned {
			put = insertKept
		}
		if err := put(ctx, tx, id, m); err != nil {
			return 0, err
		}
		stored++
		calls += len(m.GetToolCalls())
		rules.keep(rowOutcome{Outcome: sessions.Outcome{ID: m.GetId(), Disposition: sessions.BatchAppended, Version: m.GetVersion()}})
	}
	if rules.direct {
		// Appending a new message directly clears any prior session end markers.
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = message_count + ?, tool_call_count = tool_call_count + ?,
			last_activity_at = MAX(COALESCE(last_activity_at, 0), ?), ended_at = NULL, end_reason = NULL WHERE id = ?`, stored, calls, now(), id)
		return stored, err
	}
	switch {
	case recounted:
		if err := recount(ctx, tx, id); err != nil {
			return 0, err
		}
	case stored > 0:
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = message_count + ?, tool_call_count = tool_call_count + ? WHERE id = ?`,
			stored, calls, id); err != nil {
			return 0, err
		}
	}
	return stored, nil
}

// holdsTurn enforces that holder owns the conversation's turn lease (fault.TurnLeaseLost otherwise).
// If the lease expired while still assigned to holder, it renews the lease for ttl seconds (or workers.LeaseTTL).
func holdsTurn(ctx context.Context, tx *sql.Tx, id, holder string, ttl float64) error {
	var held string
	var expires float64
	err := tx.QueryRowContext(ctx, `SELECT holder, expires_at FROM session_turn_leases WHERE conversation_id = `+leaseKey, id, id).
		Scan(&held, &expires)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fault.TurnLeaseLost(id, "")
	case err != nil:
		return err
	case held != holder:
		return fault.TurnLeaseLost(id, "")
	}
	at := now()
	if !leaseExpired(expires, at) {
		return nil
	}
	if ttl <= 0 {
		ttl = workers.LeaseTTL
	}
	_, err = tx.ExecContext(ctx, `UPDATE session_turn_leases SET expires_at = ? WHERE conversation_id = `+leaseKey+` AND holder = ?`, at+ttl,
		id, id, holder)
	return err
}

// insert validates m, strips reasoning fields from non-assistant messages, and delegates to insertKept.
func insert(ctx context.Context, q querier, id string, m *sessionsv1.Message) error {
	if err := storable(m); err != nil {
		return err
	}
	if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		m.Reasoning, m.Commentary, m.ReasoningTokens = "", nil, 0
	}
	return insertKept(ctx, q, id, m)
}

// storable rejects messages with an unknown role or invalid merge counts or absorbed IDs (upstream NewMessage.__post_init__).
func storable(m *sessionsv1.Message) error {
	if roles()[m.GetRole()] == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "role", "Message requires a role, so nothing was stored.")
	}
	if m.GetMerged() < 0 || m.GetUnnamed() < 0 || slices.ContainsFunc(m.GetAbsorbedIds(), func(id int64) bool { return id < 1 }) {
		return fault.Refuse(fault.ReasonInvalidParams, "merged", "Merged counts must be non-negative and absorbed row IDs must be "+
			"positive, so nothing was stored.")
	}
	return nil
}

// insertKept sanitizes strings to UTF-8, assigns UIDs, pairs tool calls, inserts the row, and updates m's ID, Time, and Version
// while preserving reasoning across all roles (upstream append_message).
func insertKept(ctx context.Context, q querier, id string, m *sessionsv1.Message) error {
	// Scrub invalid UTF-8 bytes before persistence so marshaling and readers never encounter broken UTF-8 (upstream _scrub_surrogates).
	m.ToolCallId, m.ToolName, m.FinishReason, m.Reasoning = storedText(m.GetToolCallId()), storedText(m.GetToolName()),
		storedText(m.GetFinishReason()), storedText(m.GetReasoning())
	m.Sent, m.Display, m.PlatformId, m.ToolCallUid = authority.StoredText(m.GetSent()), storedText(m.GetDisplay()), storedText(m.GetPlatformId()),
		storedText(m.GetToolCallUid())
	m.Admission, m.Once, m.Refused, m.Shown = storedText(m.GetAdmission()), storedText(m.GetOnce()), storedText(m.GetRefused()),
		storedText(m.GetShown())
	m.Uid, m.EffectDisposition = storedText(m.GetUid()), storedText(m.GetEffectDisposition())
	storeDrawn(m)
	// Keep already-valid UTF-8 carrier keys intact; normalize invalid keys in byte order for determinism.
	var unsent []string
	for key := range m.GetCarriers() {
		if storedText(key) != key {
			unsent = append(unsent, key)
		}
	}
	slices.Sort(unsent)
	for _, key := range unsent {
		data := m.Carriers[key]
		delete(m.Carriers, key)
		if _, held := m.Carriers[storedText(key)]; !held {
			m.Carriers[storedText(key)] = data
		}
	}
	for _, item := range m.GetMedia() {
		if item != nil {
			item.MimeType = storedText(item.GetMimeType())
		}
	}
	for _, item := range m.GetAttachments() {
		if item != nil {
			item.Reference, item.Failure = storedText(item.GetReference()), storedText(item.GetFailure())
		}
	}
	for _, item := range m.GetInjections() {
		if item == nil {
			continue
		}
		item.From, item.Did = storedText(item.GetFrom()), storedText(item.GetDid())
		for i, threat := range item.GetThreats() {
			item.Threats[i] = storedText(threat)
		}
	}
	if spent := m.GetSpent(); spent != nil {
		spent.CostStatus, spent.CostSource, spent.PricingVersion = storedText(spent.GetCostStatus()), storedText(spent.GetCostSource()),
			storedText(spent.GetPricingVersion())
		spent.Tier, spent.Mode = storedText(spent.GetTier()), storedText(spent.GetMode())
	}
	if m.Uid == "" {
		m.Uid = strs.Random(16)
	}
	stampCalls(m)
	if err := pairCall(ctx, q, id, m); err != nil {
		return err
	}
	o, err := encodeOwned(m)
	if err != nil {
		return err
	}
	var metadata any
	// Populate display metadata only from explicitly set drawn fields and refusal notices (upstream _message_row_params).
	held := drawn(m)
	if notice := m.GetRefused(); notice != "" {
		held["content_refused"] = map[string]string{"notice": notice}
	}
	if len(held) > 0 {
		data, err := json.Marshal(held)
		if err != nil {
			return err
		}
		metadata = string(data)
	}
	at := now()
	// Check whole seconds first so extreme timestamps cannot overflow nanosecond conversion.
	if t := m.GetTime(); t != nil && sessions.Trusted(float64(t.GetSeconds())) {
		if given := seconds(t.AsTime()); sessions.Trusted(given) {
			at = given
		}
	}
	result, err := q.ExecContext(ctx, `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name, effect_disposition,
		timestamp, token_count, finish_reason, reasoning, failed, payload, active, compacted, summary, api_content, display_kind, display_slot,
		display_metadata, model_only, message_uid, absorbed_message_uids, tool_call_uids, tool_call_uid, platform_message_id, observed, admission,
		once_key)
		VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, 0), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?,
		NULLIF(?, ''), NULLIF(?, ''), (SELECT MIN(prior.id) FROM messages prior WHERE prior.session_id = ? AND prior.message_uid = ?), ?, ?, ?,
		NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''))`,
		id, roles()[m.GetRole()], o.content, o.calls, m.GetToolCallId(), m.GetToolName(), m.GetEffectDisposition(), at, m.GetTokens(),
		m.GetFinishReason(), m.GetReasoning(), boolInt(m.GetFailed()), o.payload, boolInt(!m.GetCompacted() && !m.GetRemoved()),
		boolInt(m.GetCompacted()), boolInt(m.GetSummary()), m.GetSent(), m.GetDisplay(), id, m.GetUid(), metadata, boolInt(m.GetModelOnly()), m.GetUid(), o.absorbed, o.uids, m.GetToolCallUid(), m.GetPlatformId(),
		boolInt(m.GetObserved()), m.GetAdmission(), m.GetOnce())
	if err != nil {
		return err
	}
	if m.Id, err = result.LastInsertId(); err != nil {
		return err
	}
	m.Time = timestamppb.New(fromSeconds(at))
	m.Version = o.version(m)
	return nil
}

// payloadOf deterministically encodes extension fields that do not have dedicated columns, or returns nil when all are empty.
func payloadOf(m *sessionsv1.Message) ([]byte, error) {
	if len(m.GetCarriers()) == 0 && len(m.GetMedia()) == 0 && m.GetShown() == "" && len(m.GetAttachments()) == 0 && m.GetSpent() == nil &&
		len(m.GetInjections()) == 0 {
		return nil, nil
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(&sessionsv1.Message{Carriers: m.GetCarriers(), Media: m.GetMedia(), Shown: m.GetShown(),
		Attachments: m.GetAttachments(), Spent: m.GetSpent(), Injections: m.GetInjections()})
}
