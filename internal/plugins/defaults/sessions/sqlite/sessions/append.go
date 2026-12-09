package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

func (s *store) Append(ctx context.Context, id string, list ...*sessionsv1.Message) error {
	if len(list) == 0 {
		return nil
	}
	// A message no write stores refuses the append before the store is touched (upstream NewMessage)
	for _, m := range list {
		if err := storable(m); err != nil {
			return err
		}
	}
	// A write tried again, and a write that failed, leave no id, time or uid of a rolled back insert on the caller's messages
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
		refused := fault.Refuse(fault.ReasonInvalidParams, "messages", "A batch holds no message at one of its places, so nothing was stored.")
		return nil, &sessions.BatchError{Err: refused}
	}
	// A message no write stores refuses the whole batch before the first chunk commits and before any message is stamped (upstream
	// NewMessage refuses it before append_batch runs)
	for _, m := range messages {
		if err := storable(m); err != nil {
			return nil, &sessions.BatchError{Err: err}
		}
	}
	// Every message that names no stored row gets its uid, and each of its tool calls a uid, before the first write, and such a result the uid
	// of the call it answers among the messages before it (batchPair). A retry of the batch then stores the same uids, and the uids a failed
	// batch leaves on the messages are the ones it would have stored, also for a result whose call a chunk before it stored. A message that
	// names a row takes the uids of that row, and a restored message keeps calls without uids for the compare with its row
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

// appendChunk stores one chunk of a batch in one write and returns the outcome of each of its messages. The write refuses with *Elsewhere
// while another live process runs the session, and with sessions.ErrNotFound for a session the store does not have. The chunk is then
// appended under the guards of every transcript append that holds no turn lease (appendTx): a session a summary ended refuses with a
// *fault.CompressionClosed, a session that ended otherwise keeps its end, and no activity is stamped
func (s *store) appendChunk(ctx context.Context, id string, list []*sessionsv1.Message) ([]sessions.Outcome, error) {
	var done []rowOutcome
	// A write tried again, and a write that failed, leave no id, time or version of a rolled back write on the caller's messages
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

// batchPair gives a result of a batch that has no call uid the uid of the call it answers among the messages before it in the batch, by the
// rule pairCall applies to the stored rows: the newest reply whose calls name a spelling of the result's id answers with the uid of the last
// of those calls that has one. The search stops at a user message, after which a result never pairs, and at a message that names a stored
// row or is restored, whose row the write has not resolved yet, so insert's pairCall pairs a result left without a call uid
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

// appendRules says how one transcript append runs
type appendRules struct {
	// holder is the turn lease holder the append writes under, empty for an append that holds no turn lease
	holder string
	// ttl is the lease time in seconds that renews a lease of holder that expired, workers.LeaseTTL when zero
	ttl float64
	// direct is set for the store's own Append, which reopens a session a summary ended when nothing continued it, stores every message
	// as new, clears any other end of the session and stamps its last activity. A worker append and a batch append do none of these: a
	// session a summary ended refuses them, a message that names a stored row repairs or adopts that row instead of being stored again
	// (mendRow), and the worker stamps its activity through session.activity
	direct bool
	// reasoned keeps the reasoning of a message of every role, as Append and the worker append do
	reasoned bool
	// done, when set, receives what the append did with each message, in the order of the messages
	done *[]rowOutcome
}

// keep records what the append did with one message when the rules ask for it
func (r appendRules) keep(o rowOutcome) {
	if r.done != nil {
		*r.done = append(*r.done, o)
	}
}

// appendTx stores the messages at the end of the session inside the caller's write and returns how many it stored: the one append body of
// the store's own Append, of AppendBatch and of the receipt operations transcript.append and compression.append. With a holder, the
// append runs only while holder has the turn lease of the conversation of the session (holdsTurn). A session a summary ended then refuses
// with a *fault.CompressionClosed naming the tip of its chain, except that a direct append first reopens a session that no continuation
// follows and no live summary lock holds (reopenOrphan). Both checks run for an empty list too. Each message is stored with insert, which
// gives it its id, time, uid and version, save that a message of an append that is not direct and that names a stored row of the session,
// by its id, by its uid with its version, or as a restored copy, repairs or adopts that row instead (mendRow). The session counts the messages
// stored and their tool calls, and counts its rows again when a repair changed how many tool calls a row holds
func (s *store) appendTx(ctx context.Context, tx *sql.Tx, id string, list []*sessionsv1.Message, rules appendRules) (int, error) {
	if rules.holder != "" {
		if err := holdsTurn(ctx, tx, id, rules.holder, rules.ttl); err != nil {
			return 0, err
		}
	}
	// A summary ended the session only when it has an end time with that reason, as upstream's _ended_by_compression reads it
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
		// A new message reopens an ended session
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

// holdsTurn refuses a transcript write of holder with fault.TurnLeaseLost unless holder has the turn lease of the conversation of the
// session (leaseKey). A lease of holder that expired is free to take and not taken yet, so while it still names holder the write renews it
// for ttl seconds from now, workers.LeaseTTL when ttl is zero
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

// insert stores one message in the session. It sets the message id, time and uid, gives each tool call without a uid its uid and a tool
// result without a call uid the uid of the call it answers (pairCall), and sets the version of the stored row. The row's display slot is
// the id of the first row the session stored with the uid, written by this statement once and NULL when the row is that first row, so every
// copy of a message shows at the place where the session first stored the message. The refusal notice and the data use go into the display
// metadata, so a copy and an import of the message keep them. A message given a time outside the trust window of sessions.Trusted is stored
// at the time of the write, as a message given no time is, so no row holds a time that was never real. Reasoning is kept on an assistant
// message alone, the one role a provider reasons in: a message of any other role loses the reasoning it carries before it is stored, so a
// batch, a replacement, a compaction, a copy and an import never store reasoning a message picked up on its way (upstream
// _insert_message_rows). Only the store's own Append keeps the reasoning of every role, through insertKept. Every text the message holds is
// stored as UTF-8, each byte that is no UTF-8 made the replacement character, and the message takes those texts. A message no write stores
// (storable) is refused before anything is stored or changed on it, and the caller's write then rolls back
func insert(ctx context.Context, q querier, id string, m *sessionsv1.Message) error {
	if err := storable(m); err != nil {
		return err
	}
	if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
		m.Reasoning = ""
	}
	return insertKept(ctx, q, id, m)
}

// storable refuses a message no transcript write stores: one without a role the store knows, and one whose merge marks are not counts
// from 0 or name a row id below 1. Every write refuses it before anything is stored (upstream NewMessage.__post_init__)
func storable(m *sessionsv1.Message) error {
	if roles[m.GetRole()] == "" {
		return fault.Refuse(fault.ReasonInvalidParams, "role", "A message needs a role, so nothing was stored.")
	}
	if m.GetMerged() < 0 || m.GetUnnamed() < 0 || slices.ContainsFunc(m.GetAbsorbedIds(), func(id int64) bool { return id < 1 }) {
		return fault.Refuse(fault.ReasonInvalidParams, "merged", "A message counts the rows merged into it from 0 and names them by ids from "+
			"1, so nothing was stored.")
	}
	return nil
}

// insertKept is insert with the reasoning of the message kept whatever its role, the way the store's own Append stores a message
// (upstream append_message). Its one caller, Append, refuses every message storable refuses before its write begins
func insertKept(ctx context.Context, q querier, id string, m *sessionsv1.Message) error {
	// Each text a TEXT column or the payload keeps is UTF-8, as the text and the calls are kept: a byte that is no UTF-8 becomes the
	// replacement character before the message is stored, so a read never hands out a message that can't be sent and the payload marshals
	// (upstream _scrub_surrogates). The message then holds what its row holds, and its version is the one a read of the row computes
	m.ToolCallId, m.ToolName, m.FinishReason, m.Reasoning = storedText(m.GetToolCallId()), storedText(m.GetToolName()),
		storedText(m.GetFinishReason()), storedText(m.GetReasoning())
	m.Sent, m.Display, m.PlatformId, m.ToolCallUid = authority.StoredText(m.GetSent()), storedText(m.GetDisplay()), storedText(m.GetPlatformId()),
		storedText(m.GetToolCallUid())
	m.Admission, m.Once, m.Refused, m.Shown = storedText(m.GetAdmission()), storedText(m.GetOnce()), storedText(m.GetRefused()),
		storedText(m.GetShown())
	m.Uid, m.EffectDisposition = storedText(m.GetUid()), storedText(m.GetEffectDisposition())
	// A carrier key that was UTF-8 keeps its entry, and a key that was not takes its UTF-8 form while no other entry holds that form, the
	// keys taken in the order of their bytes so the stored payload is the same on every try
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
	drawn := map[string]any{}
	if notice := m.GetRefused(); notice != "" {
		drawn["content_refused"] = map[string]string{"notice": notice}
	}
	// The data use goes into the display metadata, and an empty one adds nothing (upstream _message_row_params)
	if len(m.GetDataUse()) > 0 {
		for i, use := range m.GetDataUse() {
			m.DataUse[i] = storedText(use)
		}
		drawn["data_use"] = m.GetDataUse()
	}
	if len(drawn) > 0 {
		data, err := json.Marshal(drawn)
		if err != nil {
			return err
		}
		metadata = string(data)
	}
	at := now()
	// The whole seconds are checked first, so a time far past the window never reaches a count of nanoseconds that would overflow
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
		id, roles[m.GetRole()], o.content, o.calls, m.GetToolCallId(), m.GetToolName(), m.GetEffectDisposition(), at, m.GetTokens(),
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

// payloadOf returns the payload column of the message: the parts that have no column of their own, encoded with map keys in order so equal
// parts always give equal bytes. It returns nil, which stores NULL, when the message has none of those parts
func payloadOf(m *sessionsv1.Message) ([]byte, error) {
	if len(m.GetCarriers()) == 0 && len(m.GetMedia()) == 0 && m.GetShown() == "" && len(m.GetAttachments()) == 0 && m.GetSpent() == nil &&
		len(m.GetInjections()) == 0 {
		return nil, nil
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(&sessionsv1.Message{Carriers: m.GetCarriers(), Media: m.GetMedia(), Shown: m.GetShown(),
		Attachments: m.GetAttachments(), Spent: m.GetSpent(), Injections: m.GetInjections()})
}
