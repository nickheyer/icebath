package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// unchanged refuses a compaction with ErrStale when the session was edited in place after the summary was made at the given revision, or
// was already continued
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

// heldUnchanged lets a compaction whose revision moved go on while the session was not continued and every stored message the summary
// read is still active and holds what the summary read, and refuses with ErrStale otherwise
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

// asGiven returns a function that puts back on the caller's messages what a transcript write stamps on them: the id, time and uid that an
// insert sets, and the absorbed uids and fold flags that a compaction sets. A write runs it before every attempt and after a failure.
// SQLite gives the id of a rolled back insert to a later row, so a kept id would name another writer's row, and a compaction tried again
// would take a message it stamped in the attempt before for a message already stored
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

// compaction is one in-place compaction of the transcript of a session: what Compact stores, and what a worker's receipted compaction
// stores through the same body, so the two can't drift apart
type compaction struct {
	session string
	// through is the watermark: the highest message id the summary read, math.MaxInt64 when it read every message. Without covered, the
	// active messages up to it are folded as summarized and those after it, stored while the summary was made, follow the messages the
	// compaction stores. With covered it bounds the stored messages that a held message without an id may name
	through int64
	// revision is the transcript revision the summarized messages were read at. A session edited in place since that read, or continued
	// since, refuses the compaction with ErrStale. Nil checks no revision
	revision *int64
	// held are the stored messages the summary read, which let the compaction go on after the revision moved while none of them changed
	held []*sessionsv1.Message
	// messages take the place of the folded messages, the summary first. Messages at the start that carry the id of an active stored
	// message and give the model what it gives stay as they are stored (keptAsStored)
	messages []*sessionsv1.Message
	// patch changes the model settings of the session in the same write: each key takes its value and a nil value removes its key. Nil
	// leaves the settings alone
	patch map[string]any
	// holder is the summary lock the compaction runs under, empty for a compaction without one. A lock another holder has, an expired lock
	// and a missing lock refuse the compaction with fault.ErrCompressionInProgress
	holder string
	// tail counts the messages at the end of messages that carry the tail the summary kept verbatim. The stored messages they stand for are
	// superseded by them, so a stored message they carry stops being a second copy for search and display
	tail int
	// carried lists held messages that messages carry over unchanged where they are not the tail at their end, such as the head and the
	// tail around the marker of a micro compaction. Their stored messages are superseded the same way. Nil for none
	carried []*sessionsv1.Message
	// covered lists the ids of the stored messages the compressor held, the proof that folds only what the summary read: every other
	// active message, a gap below the newest one held included, follows the messages the compaction stores. Nil keeps the watermark, and an
	// empty list is a proof that holds nothing
	covered []int64
	// unresolved lists the held messages without an id, which the proof names inside the write from the marks the repair of alternating
	// messages left on them, or falls back to the watermark when it can't. Nil for none
	unresolved []*sessionsv1.Message
}

// compactTx stores the compaction inside the caller's write (upstream _archive_and_compact_on_conn and _archive_named_rows). The active
// messages the summary read are folded away and stay visible: the messages the proof of covered names, else every message up to the
// watermark. The compaction's messages are stored in their place for the model, and every unseen active message, one stored while the
// summary was made or a gap the proof does not name, is copied whole after them with every column it has while its original is marked
// removed, unless the compaction's messages carry it already. A moved message's reactions go with its copy. A stored message that the
// compaction's messages carry over is superseded by its copy: it is marked removed, its reactions going with the row the user is shown
// for its message, when such a row stands for its message, and stays folded when its copy is for the model alone. A stored message that a
// superseded window holds because the repair of alternating messages merged it into a tail message the user is shown is taken out of view
// the same way, since that message holds its text. It counts the compression and moves the last activity of the session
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
			// The revision moves on an edit in place of any row, so the rows the summary read are compared one by one, and an edit of
			// another row lets the compaction go on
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
	// Messages at the start of the list that are active stored messages, as they are stored, stay unchanged. Every other active message
	// leaves the model's view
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
	// What the summary read: the messages the proof names, else every message up to the watermark. The rest are unseen: stored while the
	// summary was made, or a gap the compressor never held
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
	// An unseen message the compaction's messages carry already is superseded by that copy. Every other one is copied whole behind them,
	// so nothing the store keeps of it is lost and the copy shows in the place of its message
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
	// The stored messages the compaction's messages carry over are superseded: the carried messages, the messages behind the tail it kept,
	// and the unseen messages it carries as stored. The tail stands for the newest summarized messages, fewer by the tail messages that
	// carry an unseen message, and more by the messages the repair of alternating messages merged into one of them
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
	// The uids that a tail message the user is shown absorbed by a merge, as the caller gave them. Such a message holds the text of the
	// stored messages folded into it, so a superseded one of them leaves the view the way the original of the message's own uid does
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
		// The copy is the row a person is shown for the moved message, so its reactions go with it
		if err := moveReactions(ctx, tx, row, clone, id); err != nil {
			return err
		}
	}
	// A superseded message is taken back when an active row the user is shown now stands for its message, the way a moved message is. When
	// the copy that carries it is for the model alone, the user keeps seeing the original, which stays folded history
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
		// The reactions on a superseded message taken back go with the row the user is shown for its message now, as a moved message's go
		// with its copy. A reaction by an author who reacted to that row already stays behind, since an author reacts to a row once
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
	// The messages it stores are new to the session, as those an append stores are, so they move its last activity the same way, and the
	// compression is counted with it
	_, err = tx.ExecContext(ctx, `UPDATE sessions SET last_activity_at = MAX(COALESCE(last_activity_at, 0), ?), compressions = compressions + 1
		WHERE id = ?`, now(), id)
	return err
}

// keptAsStored reports whether the message names an active stored message of the session and gives the model what that row gives it: the
// row's identity, model text, reasoning and provider records. A message that names its row but was rewritten since, such as a stored
// message a summary was merged into, is stored as a new message instead
func keptAsStored(ctx context.Context, q querier, session string, m *sessionsv1.Message) (bool, error) {
	rows, err := query(ctx, q, `SELECT `+messageColumns+` FROM messages WHERE session_id = ? AND active = 1 AND id = ?`, session, m.GetId())
	if err != nil || len(rows) == 0 {
		return false, err
	}
	return identify(rows[0]) == identify(m) && replaysAs(rows[0], m, true), nil
}

// one reads a single message by its id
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

// cloneMessageRow copies the stored message row into the session as a new row and returns the id of the copy. The copy keeps every column
// of its source except its id, its session and the state given: active, compacted, and model-only, which the copy keeps from its source
// unless shown makes it a row for display. Its display slot follows the rule of every insert: the id of the first row of its message uid in
// the session, or none when the copy is that first row. It copies no reaction; a caller whose copy takes the place of the row a person is
// shown moves them with moveReactions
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

// moveReactions moves the reactions on the row from to the row to of the session, which a person is shown for the message in its place,
// as a prune's twin takes them
func moveReactions(ctx context.Context, tx *sql.Tx, from, to int64, session string) error {
	_, err := tx.ExecContext(ctx, `UPDATE message_reactions SET message_id = ?, session_id = ? WHERE message_id = ?`, to, session, from)
	return err
}

// moveShownReactions moves the reactions on the row the parent shows for the message uid to the continuation's row to, which the lineage
// shows for the message now. A uid the parent shows no row for moves nothing
func moveShownReactions(ctx context.Context, tx *sql.Tx, parent, child, uid string, to int64) error {
	if uid == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE message_reactions SET message_id = ?1, session_id = ?2 WHERE message_id = (SELECT id FROM messages
		WHERE session_id = ?3 AND message_uid = ?4 AND model_only = 0 AND (active = 1 OR compacted = 1) ORDER BY active DESC, id DESC LIMIT 1)`,
		to, child, parent, uid)
	return err
}

// summaryLockHeld reports whether the holder has the summary lock on the session and the lock has not expired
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
	return holder != "" && current == holder && expires > now(), nil
}

// overlayConfig sets each key of the patch in the model settings: a nil value removes its key, and any other value takes the place of
// what the key held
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
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "the model settings given for the continuation are not a JSON object")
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
	// This process runs the continuation, and the session it continues has no owner
	s.registry.Owning()
	return s.Get(ctx, childID)
}

// publication is the publication of the continuation of a session that compression ends: what Continue stores, and what a worker's
// receipted publication stores through the same body, so the two can't drift apart
type publication struct {
	parent string
	// child is the id of the continuation, empty to mint one
	child string
	// revision is the transcript revision the summarized messages were read at. A parent edited in place since that read, or continued
	// since, refuses the publication with ErrStale. Nil checks no revision
	revision *int64
	// messages are the first messages of the continuation, the summary first. The publication refuses an empty list
	messages []*sessionsv1.Message
	// model is the model of the continuation, empty for the parent's
	model string
	// config changes the model settings the continuation takes from its parent: each key takes its value and a nil value removes its key
	config map[string]any
	// prompt is the system prompt of the continuation, nil for the parent's and empty for none
	prompt *string
	// directory, surface and profile are the folder, the surface label and the profile of the continuation, each empty for the parent's
	directory, surface, profile string
	// holder is the summary lock the publication runs under. Refresh renews the lock for ttl before lease checks it, and a lease that
	// holder does not have, or that expired, refuses the publication with fault.ErrCompressionBusy
	holder         string
	lease, refresh bool
	ttl            time.Duration
	// watermark is the highest active message id of the parent that the messages stand for. The parent's active messages after it, up to
	// ceiling when it is set, were stored while the summary was made, and copies of them follow the messages in the continuation. Nil
	// copies none
	watermark, ceiling *int64
	// rehome moves the inputs queued for the parent to the continuation in the same write, by the rule of the ledger's rehome. Continue
	// sets it, because the process that runs a session admits its inputs to the session it runs and goes on in the continuation. The
	// publication of a worker and the summary of a local conversation leave it unset: their queue stays with the session its inputs were
	// admitted to, and only the sessions a turn ran through follow the continuation
	rehome bool
}

// goalCleared is the status of a goal its session no longer works on, in the goal record that the agent keeps under goalKey
const goalCleared = "cleared"

// worktreesKey is the one key of workers.Sidecars that belongs to the conversation, the checkouts its lanes worked in, which a
// continuation takes over from its parent
const worktreesKey = "_worktrees"

// standingGoal reports whether the stored goal record is a goal its session still holds: a goal with text whose status is not cleared,
// which a continuation takes over from its parent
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

// continuationConfig returns the model settings of a continuation, NULL for none: those of the parent without the compressor's state of
// the parent's own transcript, with the given settings over them key by key. It also reports whether the standing goal of the parent
// moves on to the continuation, which it does unless the given settings name a goal of their own
func continuationConfig(parent string, given map[string]any) (any, bool, error) {
	merged := map[string]json.RawMessage{}
	if parent != "" {
		if err := json.Unmarshal([]byte(parent), &merged); err != nil || merged == nil {
			merged = map[string]json.RawMessage{}
		}
	}
	// The usage anchor, the trim runway and the rest of what the compressor keeps of the parent's transcript start over in the
	// continuation, as upstream carries only the conversation's own keys (_CONVERSATION_MODEL_CONFIG_KEYS)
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

// continueTx publishes the continuation inside the caller's write and returns its id. In one write the parent is closed for compression,
// the continuation is made from the parent's record with this process as its owner, the parent's standing goal moves on to it, the
// inputs queued for the parent wait for it when the publication rehomes them, it gets the parent's notices, the publication's messages
// and copies of the parent's messages stored past the watermark, the receipt and route of a local conversation move on to it, it takes
// the parent's title, and a conversation that only the idle sweep archived comes back.
//
// Each message copied in that is for the model alone carries the row of the parent that a person is shown for its message, folded and for
// display, right after it, so the continuation shows every message it carries without its parent. An end of the parent that no person
// chose gives way to the end for compression. The publication is refused when the store does not have the parent, when the parent ended
// for any reason but an import, when it has no messages and when the continuation's id is taken
func (s *store) continueTx(ctx context.Context, tx *sql.Tx, p publication) (string, error) {
	id := p.parent
	// The lease is checked before anything about the parent, so a publication under a lease its holder lost is refused as busy also
	// when the parent is gone or the summary hands nothing over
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
	// A parent the store does not have is a parent the publication can't close, refused before the owner check reads it
	if stored, err := sessionStored(ctx, tx, id); err != nil {
		return "", err
	} else if !stored {
		return "", fault.CompressionPublishRefused(id, "The session "+id+" is not in the store, so its summary was not saved.")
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
		// Every end a person or the store chose refuses: a boundary, a summary's, the end of a session whose chat a repair gave to another
		// (upstream refuses each end that is not automatic, is_automatic_end_reason)
		if parent.GetEndReason() != sessions.EndImported {
			return "", fault.CompressionPublishRefused(id, "The session "+id+" ended before its summary was saved, so nothing was written.")
		}
		// The end an imported session arrived with, which no person chose here, gives way to the end for compression below
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, end_reason = NULL WHERE id = ?`, id); err != nil {
			return "", err
		}
	}
	if len(p.messages) == 0 {
		return "", fault.CompressionPublishRefused(id, "The summary for the session "+id+" hands no message to the session that continues it, "+
			"so nothing was written.")
	}
	// The parent's end, the continuation's start and a minted continuation id come from one clock reading, so the id carries the second
	// the continuation started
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
	// The continuation takes the surface that made its parent, and while no surface is known for the parent yet the surface it goes on on,
	// which its compression ancestors take too once the parent is closed (upstream created_surface of the parent, else of the source given)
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
	// The continuation keeps the parent's route, peer, prompt, tools, project, billing and marks, and its folder, surface and profile unless
	// the publication gives its own, a parent without a profile giving the store's, and counts every earlier compression in the conversation
	// and the compression that made it
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, owner, owner_since, created_by, relation, conversation_id,
		subagent_id, transcript_path, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json,
		transport_profile, model, model_config, system_prompt_hash, tool_names, tools_hash, parent_session_id, project_id, started_at, cwd, git_branch,
		git_repo_root, billing_provider, billing_base_url, billing_mode, pinned, hidden, archived, auto_archived, yolo, last_read_at, compressions)
		SELECT ?, ?, ?, COALESCE(NULLIF(?, ''), surface), ?, ?, COALESCE(NULLIF(created_by, ''), ?), ?,
		conversation_id, subagent_id, transcript_path, account, effort, speed, route_from, user_id, session_key, chat_id, chat_type, thread_id,
		display_name, origin_json, transport_profile, COALESCE(NULLIF(?, ''), model), ?, system_prompt_hash, tool_names, tools_hash, id, project_id, ?,
		COALESCE(NULLIF(?, ''), cwd), git_branch, git_repo_root, billing_provider, billing_base_url, billing_mode,
		pinned, hidden, archived, auto_archived, yolo, last_read_at, compressions + 1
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
	// The standing goal goes on in the continuation, which took it with the parent's settings, and the parent no longer holds it
	if handOver {
		if err := reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			delete(merged, goalKey)
			return nil
		}); err != nil {
			return "", err
		}
	}
	// The inputs queued for the session wait for its continuation, every sender's, while no input of the session has an unknown outcome
	if p.rehome {
		if _, err := s.rehomeIn(ctx, tx, id, childID, ""); err != nil {
			return "", err
		}
	}
	// The continuation shows the earlier session's notices before its own messages, the same way the windows that watched it show them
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
	closed, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, end_reason = ?, owner = '', owner_since = NULL WHERE id = ? AND ended_at IS NULL`,
		at, sessions.EndCompression, id)
	if err != nil {
		return "", err
	}
	if n, err := closed.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", fault.CompressionPublishRefused(id, "")
	}
	// A continuation on a known surface gives it to the compression ancestors that have none, now that the closed parent leads to it
	// (upstream stamp_compression_ancestors)
	if err := stampAncestors(ctx, tx, childID); err != nil {
		return "", err
	}
	// The receipt of a local conversation and its route move on to the continuation in the same write, so the conversation never routes to
	// a session a summary closed (upstream advance_local_target)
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
	// A conversation that goes on is live again, unless a person archived it
	if parent.GetArchived() {
		if _, err := unarchiveSwept(ctx, tx, childID); err != nil {
			return "", err
		}
	}
	return childID, nil
}

// rehomeIn moves the queued inputs of the session from whose sender's principal starts with prefix to the session to, inside the caller's
// write, and returns the moved ids in queue order. It is the body of the ledger's RehomeQueued, and Continue runs it with an empty prefix,
// which every sender's principal starts with. Nothing moves while from has an input of unknown outcome, because its queue waits behind
// that input. When inputs are to move, a from that another live process runs is refused before any of them moves. Each moved input
// keeps its id, its request id and its place in the queue, its lineage starts again at to, and its digest is keyed to to, so an exact
// retry sent to to answers it. When any input moved, the runtime revision of each of the two sessions moves forward by one. The caller
// runs the epoch fence and makes sure that to is a session of the store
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
	// Each of the two sessions moves forward by one, so a rehome onto the session the inputs are on moves it forward by two
	for _, id := range []string{from, to} {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_revision = runtime_revision + 1 WHERE id = ?`, id); err != nil {
			return nil, err
		}
	}
	return moved, nil
}

// carryShown copies into the continuation, folded and for display, the row of the parent that a person is shown for the message uid,
// right after the continuation's copy of the message for the model alone. A uid carried already, a uid the continuation shows a row for
// and a uid the parent shows no row for copy nothing. The reactions on the parent's row go with the copy that shows the message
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

// carryTail copies into the continuation, after its messages, every active message of the parent past the watermark and up to the ceiling
// when it is set, in order and whole. The originals stay in the closed parent. A copy for the model alone carries the row the parent shows
// for its message, as the publication's messages do. The reactions on the parent's row go with the copy that shows the message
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

// unarchiveSwept un-archives the conversation of the session when only the idle sweep archived it, which every archived session of the
// conversation then records. A conversation a person archived, in any of its sessions, stays archived. It reports whether a session was
// un-archived. A continuation of an archived conversation runs it, and so does each verb that takes an archived conversation up again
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

// continuationStep finds the step a walk of a compression chain takes from a session: the continuation of the session, when the session
// ended for compression. Of several it takes the one that was compressed again, then one that did not end, then the most recent by
// stepRecency (guards.go), then the latest started, then the greatest id
const continuationStep = `SELECT c.id FROM sessions p JOIN sessions c ON c.parent_session_id = p.id
	WHERE p.id = ? AND p.end_reason = 'compression' AND c.relation = 'continuation'
	ORDER BY CASE WHEN c.end_reason = 'compression' THEN 0 WHEN c.ended_at IS NULL THEN 1 ELSE 2 END, ` + stepRecency + ` DESC,
	c.started_at DESC, c.id DESC LIMIT 1`

// chainFrom walks the compression chain forward from the session, the session first and the tip last, following at most
// sessions.ChainLimit steps and never coming back to a session it passed. An empty id gives an empty list, and a session the store does
// not have gives the session alone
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

// tipOn returns the tip of the compression chain of the session, or the session itself when nothing continued it. A write runs it on its
// own transaction, so no continuation is published between finding the tip and writing to it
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

// compressionLineage returns the compression chain that holds the session, oldest first: it climbs from the session to the root of its
// chain over continuations of sessions that ended for compression, then walks forward from the root as Tip does, each way at most
// sessions.ChainLimit steps. A session off the chain the walk takes, such as a second continuation of one parent, reads as the session
// alone, and a session the store does not have reads as an empty list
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

// endedLockHolder returns the holder of the summary lock on the session when the process that holds it has ended, and an empty string
// otherwise. It reads before the write that reopens the session, because the test whether a process still runs reads that process's lock
// file, and no file is read while the write lock is held. A holder that names no process waits for its lock to expire (holderLives)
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

// reopenOrphan clears the compression end of the session inside the caller's write when no continuation follows it and no live summary
// lock holds it, and reports whether it did. A lock that expired, or whose holder is ended, a holder endedLockHolder found before the
// write, is deleted first, and only while it is still the lock that was read, so a summarizer that renewed its lock meanwhile keeps the
// session closed. A session another live process runs is left to that process. False writes nothing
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

// counterColumns names the column of each compression counter
var counterColumns = map[sessions.Counter]string{
	sessions.CounterFallback:    "compression_fallback_streak",
	sessions.CounterIneffective: "compression_ineffective_count",
	sessions.CounterOverload:    "compression_overload_streak",
}

// countSQL returns the stored count in the column, a count that is negative or not a number read as 0
func countSQL(column string) string {
	return `CASE WHEN typeof(` + column + `) IN ('integer', 'real') THEN MAX(CAST(` + column + ` AS INTEGER), 0) ELSE 0 END`
}

// lastDeadline is the latest recovery deadline that reads as a time, the last second of the year 9999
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
	column, ok := counterColumns[counter]
	if !ok {
		return fault.Refuse(fault.ReasonInvalidParams, "counter", "the compression counter to store is not one the store keeps")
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

// setCompressionColumn writes the value into the compression column of the session, whichever process runs the session, and tells the
// watchers when the store has the session. A session the store does not have writes nothing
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
