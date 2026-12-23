package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// unchanged returns ErrStale if the session transcript was modified after revision or already ended by compression.
func unchanged(ctx context.Context, tx *sql.Tx, id string, revision int64) error {
	var current int64
	var reason sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT transcript_revision, end_reason FROM sessions WHERE id = ?`, id).Scan(&current, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	}
	if err != nil {
		return err
	}
	if current != revision || reason.String == sessions.EndCompression {
		return sessions.ErrStale
	}
	return nil
}

// heldUnchanged allows compaction when revision moved if the session was not compression-ended
// and every active message read by the summary remains active and unmodified, or returns ErrStale otherwise.
func heldUnchanged(ctx context.Context, tx *sql.Tx, id string, held []*sessionsv1.Message) error {
	var reason sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT end_reason FROM sessions WHERE id = ?`, id).Scan(&reason); err != nil {
		return err
	}
	if reason.String == sessions.EndCompression {
		return sessions.ErrStale
	}
	var ids []int64
	for _, m := range held {
		if m.GetId() > 0 && !slices.Contains(ids, m.GetId()) {
			ids = append(ids, m.GetId())
		}
	}
	for chunk := range slices.Chunk(ids, 900) {
		args := make([]any, 0, len(chunk)+1)
		args = append(args, id)
		for _, row := range chunk {
			args = append(args, row)
		}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 1 AND id IN (`+marks(len(chunk))+`)`,
			args...).Scan(&active); err != nil {
			return err
		}
		if active != len(chunk) {
			return sessions.ErrStale
		}
	}
	rewritten, err := rewrittenRows(ctx, tx, id, held)
	if err != nil {
		return err
	}
	if len(rewritten) > 0 {
		return sessions.ErrStale
	}
	return nil
}

// asGiven captures caller message stamp fields (ID, time, UID, version, absorbed, visibility flags)
// and returns a restore callback invoked before retries and after rollbacks so failed writes leave neither stale SQLite row IDs nor stamps.
func asGiven(list []*sessionsv1.Message) func() {
	type stamps struct {
		id                 int64
		at                 *timestamppb.Timestamp
		uid, version       string
		absorbed           []string
		compacted, removed bool
	}
	kept := make([]stamps, len(list))
	for i, m := range list {
		kept[i] = stamps{id: m.GetId(), at: m.GetTime(), uid: m.GetUid(), version: m.GetVersion(), absorbed: slices.Clone(m.GetAbsorbed()),
			compacted: m.GetCompacted(), removed: m.GetRemoved()}
	}
	return func() {
		for i, m := range list {
			if m == nil {
				continue
			}
			k := kept[i]
			m.Id, m.Time, m.Uid, m.Version, m.Absorbed, m.Compacted, m.Removed = k.id, k.at, k.uid, k.version, slices.Clone(k.absorbed), k.compacted, k.removed
		}
	}
}

func (s *store) Compact(ctx context.Context, id string, through, revision int64, list, held []*sessionsv1.Message, patch map[string]any) error {
	given := asGiven(list)
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		given()
		return s.compactTx(ctx, tx, compaction{session: id, through: through, revision: &revision, held: held, messages: list, patch: patch})
	})
	if err != nil {
		given()
		return err
	}
	s.changed(id)
	return nil
}

// compaction configures an in-place transcript compaction shared between Compact and worker receipts.
type compaction struct {
	session string
	// through is the highest active message ID covered by the summary (math.MaxInt64 for all). Without covered,
	// active rows <= through are compacted and rows > through are cloned after replacement messages.
	// With covered, through bounds fallback lookup for source messages missing an ID.
	through int64
	// revision is the expected transcript revision before compaction, or nil to skip revision checks.
	revision *int64
	// held lists the source messages read by the summary, permitting commit after concurrent appends if none were modified.
	held []*sessionsv1.Message
	// messages replace the compacted range (summary first). Matching active prefix rows via keptAsStored stay in place.
	messages []*sessionsv1.Message
	// patch updates model_config keys (nil deletes), or nil leaves model_config untouched.
	patch map[string]any
	// holder is the required compression lock holder (empty skips lock verification).
	holder string
	// tail is the trailing message count in messages representing the preserved verbatim tail, superseding their originals.
	tail int
	// carried lists preserved source messages outside the trailing tail (such as micro-compaction boundaries).
	carried []*sessionsv1.Message
	// covered lists source row IDs proven covered by the summary, preserving concurrent gaps and later rows.
	covered []int64
	// unresolved lists un-IDed source messages resolved via merge metadata inside the transaction.
	unresolved []*sessionsv1.Message
}

// compactTx applies an in-place transcript compaction inside tx (upstream _archive_and_compact_on_conn and _archive_named_rows).
// Covered active rows fold as compacted, replacement messages are inserted, unseen or post-watermark rows are cloned after them
// with originals marked removed, superseded copies transfer reactions to shown rows, and counts/activity advance.
func (s *store) compactTx(ctx context.Context, tx *sql.Tx, c compaction) error {
	id := c.session
	if err := s.check(ctx, tx, id, true); err != nil {
		return err
	}
	if c.holder != "" {
		held, err := summaryLockHeld(ctx, tx, id, c.holder)
		if err != nil {
			return err
		}
		if !held {
			return fault.CompressionInProgress(id)
		}
	}
	if c.revision != nil {
		if err := unchanged(ctx, tx, id, *c.revision); err != nil {
			if !errors.Is(err, sessions.ErrStale) || len(c.held) == 0 {
				return err
			}
			// Compare individual source rows when transcript_revision moved due to edits elsewhere.
			if err := heldUnchanged(ctx, tx, id, c.held); err != nil {
				return err
			}
		}
	}
	if c.patch != nil {
		if err := reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			return overlayConfig(merged, c.patch)
		}); err != nil {
			return err
		}
	}
	// Preserve unchanged active prefix messages in place and replace remaining active rows.
	list := c.messages
	head := map[int64]bool{}
	for len(list) > 0 && list[0].GetId() > 0 {
		kept, err := keptAsStored(ctx, tx, id, list[0])
		if err != nil {
			return err
		}
		if !kept {
			break
		}
		head[list[0].GetId()] = true
		list = list[1:]
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, message_uid FROM messages WHERE session_id = ? AND active = 1 ORDER BY id`, id)
	if err != nil {
		return err
	}
	var live []int64
	uids := map[int64]string{}
	for rows.Next() {
		var row int64
		var uid string
		if err := rows.Scan(&row, &uid); err != nil {
			rows.Close()
			return err
		}
		if !head[row] {
			live, uids[row] = append(live, row), uid
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Partition active rows into covered (summarized) vs unseen (concurrent additions or unproved gaps).
	read, mergedAway, proved, err := provedCoverage(ctx, tx, id, c.covered, c.unresolved, c.through)
	if err != nil {
		return err
	}
	carried, err := resolveCarried(ctx, tx, id, c.carried)
	if err != nil {
		return err
	}
	named := map[int64]bool{}
	for _, row := range slices.Concat(read, carried) {
		named[row] = true
	}
	var summarized, unseen []int64
	for _, row := range live {
		if proved && named[row] || !proved && row <= c.through {
			summarized = append(summarized, row)
		} else {
			unseen = append(unseen, row)
		}
	}
	// Clone unseen rows not already preserved verbatim by replacement messages after the replacement set.
	claims, rewritten, err := carriedTail(ctx, tx, id, unseen, list)
	if err != nil {
		return err
	}
	var moved []int64
	for _, row := range unseen {
		if _, claimed := claims[row]; !claimed {
			moved = append(moved, row)
		}
	}
	// Identify superseded source rows (explicitly preserved rows, trailing preserved tail rows, and preserved unseen rows).
	superseded := slices.Clone(carried)
	if below := c.tail - carriedTailSlots(claims, len(list), c.tail); below > 0 {
		if proved {
			superseded = append(superseded, tailOriginals(summarized, below, mergedAway)...)
		} else {
			width := below + uncountedMerged(list[max(0, len(list)-c.tail):])
			superseded = append(superseded, summarized[max(0, len(summarized)-width):]...)
		}
	}
	for _, row := range unseen {
		if _, claimed := claims[row]; claimed && !rewritten[row] {
			superseded = append(superseded, row)
		}
	}
	superseded = slices.DeleteFunc(distinctIDs(superseded), func(row int64) bool { return !slices.Contains(live, row) })
	// Collect UIDs absorbed into user-visible tail messages so their folded originals are marked removed rather than compacted.
	witnessed := map[string]bool{}
	for _, m := range list[max(0, len(list)-c.tail):] {
		if !m.GetModelOnly() {
			for _, uid := range m.GetAbsorbed() {
				witnessed[uid] = true
			}
		}
	}
	if len(live) > 0 {
		listed, err := json.Marshal(live)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0, compacted = 1 WHERE session_id = ? AND active = 1
			AND id IN (SELECT value FROM json_each(?))`, id, string(listed)); err != nil {
			return err
		}
	}
	if len(moved) > 0 {
		listed, err := json.Marshal(moved)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET compacted = 0 WHERE session_id = ? AND id IN (SELECT value FROM json_each(?))`, id,
			string(listed)); err != nil {
			return err
		}
	}
	absorbed := false
	for _, m := range list {
		if m.GetSummary() && !absorbed {
			absorbed = true
			for _, row := range summarized {
				if uid := uids[row]; uid != "" && !slices.Contains(m.Absorbed, uid) {
					m.Absorbed = append(m.Absorbed, uid)
				}
			}
		}
		m.Compacted, m.Removed = false, false
		if err := insert(ctx, tx, id, m); err != nil {
			return err
		}
	}
	for _, row := range moved {
		clone, err := cloneMessageRow(ctx, tx, row, id, true, false, false)
		if err != nil {
			return err
		}
		// Transfer reactions to the cloned display row.
		if err := moveReactions(ctx, tx, row, clone, id); err != nil {
			return err
		}
	}
	// Un-compact superseded rows when a non-model-only active row now represents the message, and leave originals compacted
	// when the replacement row is model-only.
	if len(superseded) > 0 {
		listed, err := json.Marshal(superseded)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET compacted = 0 WHERE session_id = ?1 AND active = 0
			AND id IN (SELECT value FROM json_each(?2)) AND EXISTS (SELECT 1 FROM messages shown WHERE shown.session_id = ?1
			AND shown.message_uid = messages.message_uid AND shown.active = 1 AND shown.model_only = 0)`, id, string(listed)); err != nil {
			return err
		}
		// Migrate reactions from superseded rows to the active display row unless the author already reacted there.
		if _, err := tx.ExecContext(ctx, `UPDATE OR IGNORE message_reactions SET message_id = (SELECT shown.id FROM messages o JOIN messages shown
			ON shown.session_id = o.session_id AND shown.message_uid = o.message_uid AND shown.active = 1 AND shown.model_only = 0
			WHERE o.id = message_reactions.message_id ORDER BY shown.id DESC LIMIT 1) WHERE message_id IN (SELECT id FROM messages
			WHERE session_id = ?1 AND active = 0 AND compacted = 0 AND id IN (SELECT value FROM json_each(?2)))`, id, string(listed)); err != nil {
			return err
		}
	}
	var folded []int64
	for _, row := range superseded {
		if uid := uids[row]; uid != "" && witnessed[uid] {
			folded = append(folded, row)
		}
	}
	if len(folded) > 0 {
		listed, err := json.Marshal(folded)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET compacted = 0 WHERE session_id = ? AND active = 0 AND id IN (SELECT value FROM
			json_each(?))`, id, string(listed)); err != nil {
			return err
		}
	}
	if err := recount(ctx, tx, id); err != nil {
		return err
	}
	// Advance last_activity_at and increment the compression counter.
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at = MAX(COALESCE(last_activity_at, 0), ?), compressions = compressions + 1
		WHERE id = ?`, now(), id)
	return err
}

// keptAsStored reports whether m references an active session row with matching identity and model-visible fields.
func keptAsStored(ctx context.Context, q querier, session string, m *sessionsv1.Message) (bool, error) {
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND id = ?`, session, m.GetId())
	if err != nil || len(rows) == 0 {
		return false, err
	}
	return identify(rows[0]) == identify(m) && replaysAs(rows[0], m, true), nil
}

// one reads a single message by row ID.
func one(ctx context.Context, q querier, id int64) (*sessionsv1.Message, error) {
	return scanMessage(q.QueryRowContext(ctx, `SELECT `+messageColumns+` FROM messages WHERE id = ?`, id))
}

func collectIDs(rows *sql.Rows) ([]int64, error) {
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// cloneMessageRow copies all columns except id, session_id, visibility flags, and display_slot into session,
// setting display_slot to the earliest row sharing its message_uid (or NULL if this row is first).
func cloneMessageRow(ctx context.Context, tx *sql.Tx, row int64, session string, active, compacted, shown bool) (int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_table_info('messages') WHERE name NOT IN ('id', 'session_id', 'active', 'compacted',
		'model_only', 'display_slot') ORDER BY cid`)
	if err != nil {
		return 0, err
	}
	names, err := collect(rows)
	if err != nil {
		return 0, err
	}
	columns, selected := make([]string, len(names)), make([]string, len(names))
	for i, name := range names {
		columns[i], selected[i] = sqlitex.Quote(name), "src."+sqlitex.Quote(name)
	}
	modelOnly := "src.model_only"
	if shown {
		modelOnly = "0"
	}
	result, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, active, compacted, model_only, display_slot, `+strings.Join(columns, ", ")+`)
		SELECT ?1, ?2, ?3, `+modelOnly+`, (SELECT MIN(m.id) FROM messages m WHERE m.session_id = ?1 AND m.message_uid = src.message_uid), `+
		strings.Join(selected, ", ")+` FROM messages src WHERE src.id = ?4`, session, boolInt(active), boolInt(compacted), row)
	if err != nil {
		return 0, err
	}
	return result.LastInsertId()
}

// moveReactions reassigns reactions from row from to replacement row to within session.
func moveReactions(ctx context.Context, tx *sql.Tx, from, to int64, session string) error {
	_, err := tx.ExecContext(ctx, `UPDATE message_reactions SET message_id = ?, session_id = ? WHERE message_id = ?`, to, session, from)
	return err
}

// moveShownReactions reassigns reactions from parent's display row for uid to child's row to.
func moveShownReactions(ctx context.Context, tx *sql.Tx, parent, child, uid string, to int64) error {
	if uid == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE message_reactions SET message_id = ?1, session_id = ?2 WHERE message_id = (SELECT id FROM messages
		WHERE session_id = ?3 AND message_uid = ?4 AND model_only = 0 AND (active = 1 OR compacted = 1) ORDER BY active DESC, id DESC LIMIT 1)`,
		to, child, parent, uid)
	return err
}

// summaryLockHeld reports whether holder owns a non-expired compression lock on session.
func summaryLockHeld(ctx context.Context, q querier, session, holder string) (bool, error) {
	var current string
	var expires float64
	err := q.QueryRowContext(ctx, `SELECT holder, expires_at FROM compression_locks WHERE session_id = ?`, session).Scan(&current, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return holder != "" && current == holder && !lockExpired(expires, now()), nil
}

// overlayConfig applies patch onto merged model settings (nil removes keys and other values overwrite).
func overlayConfig(merged map[string]json.RawMessage, patch map[string]any) error {
	for key, value := range patch {
		if value == nil {
			delete(merged, key)
			continue
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		merged[key] = data
	}
	return nil
}

func (s *store) Continue(ctx context.Context, id string, revision int64, child *sessionsv1.Session, list []*sessionsv1.Message) (*sessionsv1.Session, error) {
	var config map[string]any
	if raw := strings.TrimSpace(child.GetModelConfig()); raw != "" {
		if err := json.Unmarshal([]byte(raw), &config); err != nil || config == nil {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "continuation model_config is not a JSON object")
		}
	}
	given := asGiven(list)
	var childID string
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		given()
		var err error
		childID, err = s.continueTx(ctx, tx, publication{parent: id, child: child.GetId(), revision: &revision, messages: list, model: child.GetModel(),
			config: config, directory: strings.TrimSpace(child.GetDirectory()), surface: strings.ToLower(strings.TrimSpace(child.GetSurface())),
			profile: strings.TrimSpace(child.GetProfile()), rehome: true})
		return err
	})
	if err != nil {
		given()
		return nil, err
	}
	s.changed(id, childID)
	// Claiming the new continuation releases parent session ownership.
	s.registry.Owning()
	return s.Get(ctx, childID)
}

// publication configures publishing a compression continuation, shared by Continue and worker publication receipts.
type publication struct {
	parent string
	// child specifies the continuation session ID, or empty to generate an ID.
	child string
	// revision checks parent's transcript_revision before closing, or nil skips the check.
	revision *int64
	// messages seed the continuation (summary first, and must be non-empty).
	messages []*sessionsv1.Message
	// model overrides the continuation's model when non-empty.
	model string
	// config patches the parent's inherited model_config (nil deletes a key).
	config map[string]any
	// prompt overrides the continuation's system prompt when non-nil (empty clears it).
	prompt *string
	// directory, surface, and profile override inherited parent metadata when non-empty.
	directory, surface, profile string
	// holder, lease, refresh, and ttl configure optional compression lock enforcement/renewal.
	holder         string
	lease, refresh bool
	ttl            time.Duration
	// watermark and ceiling copy concurrent parent messages inserted after watermark (up to ceiling) into the continuation.
	watermark, ceiling *int64
	// rehome moves queued admissions on parent to child (enabled by Continue, and left false by worker/local publications).
	rehome bool
}

// goalCleared marks an inactive/cleared entry in the _goal sidecar.
const goalCleared = "cleared"

// worktreesKey is the conversation-scoped sidecar key preserved across continuations.
const worktreesKey = "_worktrees"

// standingGoal reports whether raw defines a non-empty goal with an uncleared status.
func standingGoal(raw json.RawMessage) bool {
	var goal struct {
		Goal   string `json:"goal"`
		Status string `json:"status"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &goal) != nil {
		return false
	}
	return strings.TrimSpace(goal.Goal) != "" && goal.Status != goalCleared
}

// continuationConfig builds continuation model_config (dropping transcript-scoped worker sidecars and applying given)
// and reports whether the parent's active standing goal migrates to the continuation.
func continuationConfig(parent string, given map[string]any) (any, bool, error) {
	merged := map[string]json.RawMessage{}
	if parent != "" {
		if err := json.Unmarshal([]byte(parent), &merged); err != nil || merged == nil {
			merged = map[string]json.RawMessage{}
		}
	}
	// Reset per-transcript sidecars while keeping conversation-scoped keys (upstream _CONVERSATION_MODEL_CONFIG_KEYS).
	for _, key := range workers.Sidecars {
		if key != worktreesKey {
			delete(merged, key)
		}
	}
	_, named := given[goalKey]
	moves := !named && standingGoal(merged[goalKey])
	if err := overlayConfig(merged, given); err != nil {
		return nil, false, err
	}
	if len(merged) == 0 {
		return nil, moves, nil
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return nil, false, err
	}
	return string(data), moves, nil
}

// continueTx creates the continuation session inside tx, copies notices/messages/tail rows and active goal,
// advances local receipts and title, unarchives auto-archived conversations, and closes parent for compression.
func (s *store) continueTx(ctx context.Context, tx *sql.Tx, p publication) (string, error) {
	id := p.parent
	// Enforce/refresh lock before inspecting parent so expired leases fail with ErrCompressionBusy even on missing parents.
	if p.refresh && p.holder != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE compression_locks SET expires_at = ? WHERE session_id = ? AND holder = ?`, now()+p.ttl.Seconds(), id,
			p.holder); err != nil {
			return "", err
		}
	}
	if p.lease {
		held, err := summaryLockHeld(ctx, tx, id, p.holder)
		if err != nil {
			return "", err
		}
		if !held {
			return "", fault.CompressionBusy(id, "")
		}
	}
	// Reject missing parent with CompressionPublishRefused before ownership checks.
	if stored, err := sessionStored(ctx, tx, id); err != nil {
		return "", err
	} else if !stored {
		return "", fault.CompressionPublishRefused(id, "Session "+id+" does not exist, so compaction was not saved.")
	}
	if err := s.check(ctx, tx, id, true); err != nil {
		return "", err
	}
	if p.revision != nil {
		if err := unchanged(ctx, tx, id, *p.revision); err != nil {
			return "", err
		}
	}
	parent, err := get(ctx, tx, id)
	if err != nil {
		return "", err
	}
	if parent.GetEnded() != nil {
		// Reject explicitly ended parents (allows imported-ended sessions per upstream is_automatic_end_reason).
		if parent.GetEndReason() != sessions.EndImported {
			return "", fault.CompressionPublishRefused(id, "Session "+id+" ended before compaction was saved.")
		}
		// Clear import end markers before setting compression end state below.
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, end_reason = NULL WHERE id = ?`, id); err != nil {
			return "", err
		}
	}
	if len(p.messages) == 0 {
		return "", fault.CompressionPublishRefused(id, "Compaction for session "+id+" provided zero continuation messages.")
	}
	// Capture one timestamp for minted child ID, parent end, and child start.
	clock := time.Now()
	childID := p.child
	if childID == "" {
		childID = sessions.NewID(clock, sessions.DefaultHex)
	}
	var taken int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, childID).Scan(&taken); {
	case err == nil:
		return "", &fault.Conflict{Entity: "session", ID: childID}
	case !errors.Is(err, sql.ErrNoRows):
		return "", err
	}
	config, handOver, err := continuationConfig(parent.GetModelConfig(), p.config)
	if err != nil {
		return "", err
	}
	at := seconds(clock)
	// Preserve parent's origin surface or fall back to resolved surface for ancestors (upstream created_surface).
	source := parent.GetSource()
	if createdSurface(source) == "" {
		if label := createdSurface(cmp.Or(p.surface, parent.GetSurface())); label != "" {
			source = label
		}
	}
	profile := cmp.Or(p.profile, parent.GetProfile())
	if profile == "" && s.config != nil {
		profile = s.config.Profile()
	}
	// Copy parent metadata, apply overrides, and increment compression count.
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, owner, owner_since, created_by, relation, conversation_id,
		subagent_id, transcript_path, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json,
		transport_profile, model, model_config, system_prompt_hash, tool_names, tools_hash, parent_session_id, project_id, started_at, cwd, git_branch,
		git_repo_root, billing_provider, billing_base_url, billing_mode, pinned, hidden, archived, auto_archived, approval_mode, last_read_at, compressions)
		SELECT ?, ?, ?, COALESCE(NULLIF(?, ''), surface), ?, ?, COALESCE(NULLIF(created_by, ''), ?), ?,
		conversation_id, subagent_id, transcript_path, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id,
		display_name, origin_json, transport_profile, COALESCE(NULLIF(?, ''), model), ?, system_prompt_hash, tool_names, tools_hash, id, project_id, ?,
		COALESCE(NULLIF(?, ''), cwd), git_branch, git_repo_root, billing_provider, billing_base_url, billing_mode,
		pinned, hidden, archived, auto_archived, approval_mode, last_read_at, compressions + 1
		FROM sessions WHERE id = ?`,
		childID, profile, source, p.surface, s.self(), at, s.self(), sessions.RelationContinuation, p.model, config, at, p.directory,
		id); err != nil {
		return "", err
	}
	if p.prompt != nil {
		if err := storePrompt(ctx, tx, childID, *p.prompt, nil); err != nil {
			return "", err
		}
	}
	// Remove migrated standing goal from parent now that continuation stores it.
	if handOver {
		if err := reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			delete(merged, goalKey)
			return nil
		}); err != nil {
			return "", err
		}
	}
	// Rehome queued admissions unless parent has an unknown-outcome admission.
	if p.rehome {
		if _, err := s.rehomeIn(ctx, tx, id, childID, ""); err != nil {
			return "", err
		}
	}
	// Copy parent session notes before continuation messages.
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_notes (session_id, after_id, text, created_at) SELECT ?, 0, text, created_at
		FROM session_notes WHERE session_id = ? ORDER BY seq`, childID, id); err != nil {
		return "", err
	}
	carried := map[string]bool{}
	for _, m := range p.messages {
		if err := insert(ctx, tx, childID, m); err != nil {
			return "", err
		}
		if m.GetModelOnly() {
			if err := carryShown(ctx, tx, id, childID, m.GetUid(), carried); err != nil {
				return "", err
			}
		} else if err := moveShownReactions(ctx, tx, id, childID, m.GetUid(), m.GetId()); err != nil {
			return "", err
		}
	}
	if p.watermark != nil {
		if err := carryTail(ctx, tx, id, childID, *p.watermark, p.ceiling, carried); err != nil {
			return "", err
		}
	}
	if err := recount(ctx, tx, childID); err != nil {
		return "", err
	}
	closed, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, end_reason = ?, owner = '', owner_since = NULL, abandoned_by = ''
		WHERE id = ? AND ended_at IS NULL`,
		at, sessions.EndCompression, id)
	if err != nil {
		return "", err
	}
	if n, err := closed.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", fault.CompressionPublishRefused(id, "")
	}
	// Backfill known surface onto untagged compression ancestors (upstream stamp_compression_ancestors).
	if err := stampAncestors(ctx, tx, childID); err != nil {
		return "", err
	}
	// Advance local conversation receipt and route to child (upstream advance_local_target).
	if err := advanceReceipt(ctx, tx, id, childID, nil); err != nil {
		return "", err
	}
	if parent.GetTitle() != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL WHERE id = ?`, id); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ?`, parent.GetTitle(),
			cmp.Or(parent.GetTitleSource(), sessions.TitleUser), childID); err != nil {
			return "", err
		}
	}
	// Unarchive auto-archived sessions while keeping explicitly archived conversations archived.
	if parent.GetArchived() {
		if _, err := unarchiveSwept(ctx, tx, childID); err != nil {
			return "", err
		}
	}
	return childID, nil
}

// rehomeIn moves queued admissions from from matching principal prefix to to inside tx, resetting lineage to [to]
// and recomputing digests. It skips movement if from has an unknown-outcome admission, checks from ownership when
// rows move, and advances runtime_revision on both sessions.
func (s *store) rehomeIn(ctx context.Context, tx *sql.Tx, from, to, prefix string) ([]string, error) {
	if unknown, err := hasUnknown(ctx, tx, from); err != nil || unknown {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+ledgerColumns+` FROM admissions WHERE session_id = ? AND status = 'queued'
		AND substr(principal_id, 1, ?) = ? ORDER BY seq`, from, utf8.RuneCountInString(prefix), prefix)
	if err != nil {
		return nil, err
	}
	queued, err := scanLedgers(rows)
	if err != nil || len(queued) == 0 {
		return nil, err
	}
	if err := s.check(ctx, tx, from, false); err != nil {
		return nil, err
	}
	walked, err := json.Marshal([]string{to})
	if err != nil {
		return nil, err
	}
	moved := make([]string, 0, len(queued))
	for _, row := range queued {
		digest, err := authority.AdmissionDigest(to, row.Payload, authority.AdmissionIntent(row.Intent))
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE admissions SET session_id = ?, lineage_json = ?, payload_digest = ? WHERE admission_id = ?
			AND status = 'queued'`, to, string(walked), digest, row.ID); err != nil {
			return nil, err
		}
		moved = append(moved, row.ID)
	}
	// Increment both sessions so self-rehome advances runtime_revision by 2.
	for _, id := range []string{from, to} {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return moved, nil
}

// carryShown clones parent's user-visible row for uid as compacted/display-only in child and migrates its reactions.
func carryShown(ctx context.Context, tx *sql.Tx, parent, child, uid string, carried map[string]bool) error {
	if uid == "" || carried[uid] {
		return nil
	}
	carried[uid] = true
	var shown int64
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE session_id = ? AND message_uid = ? AND model_only = 0 AND (active = 1 OR compacted = 1)
		LIMIT 1`, child, uid).Scan(&shown)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	err = tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE session_id = ? AND message_uid = ? AND model_only = 0 AND (active = 1 OR compacted = 1)
		ORDER BY active DESC, id DESC LIMIT 1`, parent, uid).Scan(&shown)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	clone, err := cloneMessageRow(ctx, tx, shown, child, false, true, true)
	if err != nil {
		return err
	}
	return moveReactions(ctx, tx, shown, clone, child)
}

// carryTail clones active parent rows after watermark (up to ceiling if non-nil) into child while preserving originals.
func carryTail(ctx context.Context, tx *sql.Tx, parent, child string, watermark int64, ceiling *int64, carried map[string]bool) error {
	query, args := `SELECT id, model_only, message_uid FROM messages WHERE session_id = ? AND active = 1 AND id > ?`, []any{parent, watermark}
	if ceiling != nil {
		query, args = query+` AND id <= ?`, append(args, *ceiling)
	}
	rows, err := tx.QueryContext(ctx, query+` ORDER BY id`, args...)
	if err != nil {
		return err
	}
	type tailRow struct {
		id        int64
		modelOnly bool
		uid       string
	}
	var tail []tailRow
	for rows.Next() {
		var r tailRow
		if err := rows.Scan(&r.id, &r.modelOnly, &r.uid); err != nil {
			rows.Close()
			return err
		}
		tail = append(tail, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range tail {
		clone, err := cloneMessageRow(ctx, tx, r.id, child, true, false, false)
		if err != nil {
			return err
		}
		if r.modelOnly {
			if err := carryShown(ctx, tx, parent, child, r.uid, carried); err != nil {
				return err
			}
		} else if err := moveReactions(ctx, tx, r.id, clone, child); err != nil {
			return err
		}
	}
	return nil
}

// unarchiveSwept clears archived and auto_archived across id's lineage if no segment was manually archived.
func unarchiveSwept(ctx context.Context, tx *sql.Tx, id string) (bool, error) {
	scope, err := lineage(ctx, tx, id)
	if err != nil || len(scope) == 0 {
		return false, err
	}
	for _, chunk := range chunks(scope) {
		var chosen int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id IN (`+marks(len(chunk))+`) AND archived <> 0 AND auto_archived = 0`,
			strings2any(chunk)...).Scan(&chosen); err != nil {
			return false, err
		}
		if chosen > 0 {
			return false, nil
		}
	}
	changed := false
	for _, chunk := range chunks(scope) {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET archived = 0, auto_archived = 0 WHERE id IN (`+marks(len(chunk))+`) AND archived <> 0`,
			strings2any(chunk)...)
		if err != nil {
			return false, err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return false, err
		}
		changed = changed || n > 0
	}
	return changed, nil
}

// continuationStep selects the canonical continuation child when parent ended by compression,
// preferring further-compressed children, active children, most recent activity, start time, and ID.
const continuationStep = `SELECT c.id FROM sessions p JOIN sessions c ON c.parent_session_id = p.id
	WHERE p.id = ? AND p.end_reason = 'compression' AND c.relation = 'continuation'
	ORDER BY CASE WHEN c.end_reason = 'compression' THEN 0 WHEN c.ended_at IS NULL THEN 1 ELSE 2 END, ` + stepRecency + ` DESC,
	c.started_at DESC, c.id DESC LIMIT 1`

// chainFrom walks forward along continuation edges from id up to sessions.ChainLimit, avoiding cycles.
func chainFrom(ctx context.Context, q querier, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	chain := []string{id}
	seen := map[string]bool{id: true}
	for range sessions.ChainLimit {
		var next string
		err := q.QueryRowContext(ctx, continuationStep, chain[len(chain)-1]).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		chain = append(chain, next)
	}
	return chain, nil
}

// tipOn returns the latest session in id's forward compression chain (or id itself).
func tipOn(ctx context.Context, q querier, id string) (string, error) {
	chain, err := chainFrom(ctx, q, id)
	if err != nil {
		return "", err
	}
	if len(chain) == 0 {
		return id, nil
	}
	return chain[len(chain)-1], nil
}

func (s *store) Tip(ctx context.Context, id string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return tipOn(ctx, db, id)
}

func (s *store) Lineage(ctx context.Context, id string) ([]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return compressionLineage(ctx, db, id)
}

// compressionLineage returns the canonical compression chain containing id in chronological order,
// [id] for branched-off duplicate continuations, or nil if id does not exist.
func compressionLineage(ctx context.Context, q querier, id string) ([]string, error) {
	if stored, err := sessionStored(ctx, q, id); err != nil || !stored {
		return nil, err
	}
	root := id
	climbed := map[string]bool{id: true}
	for range sessions.ChainLimit {
		var parent string
		err := q.QueryRowContext(ctx, continuationParent, root).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if climbed[parent] {
			break
		}
		climbed[parent] = true
		root = parent
	}
	chain, err := chainFrom(ctx, q, root)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(chain, id) {
		return []string{id}, nil
	}
	return chain, nil
}

func (s *store) ReopenOrphan(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, nil
	}
	ended, err := s.endedLockHolder(ctx, id)
	if err != nil {
		return false, err
	}
	reopened := false
	err = s.write(ctx, func(tx *sql.Tx) error {
		var err error
		reopened, err = s.reopenOrphan(ctx, tx, id, ended)
		return err
	})
	if err != nil {
		return false, err
	}
	if reopened {
		s.changed(id)
	}
	return reopened, nil
}

// endedLockHolder returns the lock holder name for id when its owning process has died (checked outside write locks), or "".
func (s *store) endedLockHolder(ctx context.Context, id string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	var holder string
	err = db.QueryRowContext(ctx, `SELECT holder FROM compression_locks WHERE session_id = ?`, id).Scan(&holder)
	done()
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if s.holderLives(holder) {
		return "", nil
	}
	return holder, nil
}

// reopenOrphan clears compression closure flags on uncontinued sessions if the lock is absent, expired, or owned by ended,
// returning whether the session was reopened.
func (s *store) reopenOrphan(ctx context.Context, tx *sql.Tx, id, ended string) (bool, error) {
	var closed bool
	var reason string
	err := tx.QueryRowContext(ctx, `SELECT ended_at IS NOT NULL, COALESCE(end_reason, '') FROM sessions WHERE id = ?`, id).Scan(&closed, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !closed || reason != sessions.EndCompression {
		return false, nil
	}
	var continued int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE parent_session_id = ? AND relation = ?`, id,
		sessions.RelationContinuation).Scan(&continued); err != nil {
		return false, err
	}
	if continued > 0 {
		return false, nil
	}
	var holder string
	var expires float64
	locked := true
	switch err := tx.QueryRowContext(ctx, `SELECT holder, expires_at FROM compression_locks WHERE session_id = ?`, id).Scan(&holder, &expires); {
	case errors.Is(err, sql.ErrNoRows):
		locked = false
	case err != nil:
		return false, err
	case expires >= now() && (ended == "" || holder != ended):
		return false, nil
	}
	if err := s.check(ctx, tx, id, false); err != nil {
		if errors.As(err, new(*sessions.Elsewhere)) || errors.Is(err, sessions.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if locked {
		deleted, err := tx.ExecContext(ctx, `DELETE FROM compression_locks WHERE session_id = ? AND holder = ? AND expires_at = ?`, id, holder, expires)
		if err != nil {
			return false, err
		}
		if n, err := deleted.RowsAffected(); err != nil || n != 1 {
			return false, err
		}
	}
	reopened, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, end_reason = NULL WHERE id = ? AND ended_at IS NOT NULL AND end_reason = ?`,
		id, sessions.EndCompression)
	if err != nil {
		return false, err
	}
	n, err := reopened.RowsAffected()
	return n == 1, err
}

// counterColumns returns the map from Counter values to sessions column names.
var counterColumns = sync.OnceValue(func() map[sessions.Counter]string {
	return map[sessions.Counter]string{
		sessions.CounterFallback:    "compression_fallback_streak",
		sessions.CounterIneffective: "compression_ineffective_count",
		sessions.CounterOverload:    "compression_overload_streak",
	}
})

// countSQL normalizes nullable/non-numeric SQL counts into non-negative integers.
func countSQL(column string) string {
	return `CASE WHEN typeof(` + column + `) IN ('integer', 'real') THEN MAX(CAST(` + column + ` AS INTEGER), 0) ELSE 0 END`
}

// lastDeadline is the maximum valid recovery deadline (9999-12-31T23:59:59Z).
const lastDeadline = 253402300799

func (s *store) Counters(ctx context.Context, id string) (sessions.Counters, error) {
	var out sessions.Counters
	if id == "" {
		return out, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return out, err
	}
	defer done()
	var deadline float64
	err = db.QueryRowContext(ctx, `SELECT `+countSQL("compression_fallback_streak")+`, `+countSQL("compression_ineffective_count")+`, `+
		countSQL("compression_overload_streak")+`, CASE WHEN typeof(compression_recovery_deadline) IN ('integer', 'real')
		THEN compression_recovery_deadline ELSE 0 END, `+countSQL("compressions")+` FROM sessions WHERE id = ?`, id).
		Scan(&out.Fallback, &out.Ineffective, &out.Overload, &deadline, &out.Compressions)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.Counters{}, nil
	}
	if err != nil {
		return sessions.Counters{}, err
	}
	if deadline > 0 && deadline <= lastDeadline {
		out.Recovery = fromSeconds(deadline)
	}
	return out, nil
}

func (s *store) SetCounter(ctx context.Context, id string, counter sessions.Counter, value int) error {
	column, ok := counterColumns()[counter]
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "counter", "unknown compression counter")
	}
	if id == "" {
		return nil
	}
	return s.setCompressionColumn(ctx, id, column, max(value, 0))
}

func (s *store) Overloaded(ctx context.Context, id string) (int, bool, error) {
	if id == "" {
		return 0, false, nil
	}
	var count int
	found := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		found = false
		err := tx.QueryRowContext(ctx, `UPDATE sessions SET compression_overload_streak = `+countSQL("compression_overload_streak")+` + 1 WHERE id = ?
			RETURNING compression_overload_streak`, id).Scan(&count)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, nil
	}
	s.changed(id)
	return count, true, nil
}

func (s *store) SetRecovery(ctx context.Context, id string, deadline time.Time) error {
	if id == "" {
		return nil
	}
	var stored any
	if at := seconds(deadline); !deadline.IsZero() && at > 0 {
		stored = at
	}
	return s.setCompressionColumn(ctx, id, "compression_recovery_deadline", stored)
}

// setCompressionColumn updates a single compression metadata column without requiring ownership checks,
// notifying watchers if the session exists.
func (s *store) setCompressionColumn(ctx context.Context, id, column string, value any) error {
	changed := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET `+column+` = ? WHERE id = ?`, value, id)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		changed = n > 0
		return err
	})
	if err == nil && changed {
		s.changed(id)
	}
	return err
}
