package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// These operations implement the compression family in the receipt stream: summary lock, failure cooldown, counters, watermark, orphan
// reopen, conversation boundary, lock/lease cleanup, receipted reads, and row-carrying writes. Each runs inside receipt's transaction
// (receipts.go) after fence and replay checks without committing, so refusals roll back the attempt and leave the sequence unused.

// compressionOps returns the compression operations keyed by workers.CompressionOperations, workers.ReadOperations,
// workers.CompactionOperations, and workers.OpTurnCleanup.
func (s *store) compressionOps() map[string]operation {
	return map[string]operation{
		workers.OpLockAcquire:        s.workerLock(false),
		workers.OpLockRenew:          s.workerLock(true),
		workers.OpLockHolder:         workerLockHolder,
		workers.OpCompressionCleanup: workerLockCleanup,
		workers.OpCooldownRecord:     workerCooldownRecord,
		workers.OpCooldownRestore:    workerCooldownRestore,
		workers.OpCooldownClear:      workerCooldownClear,
		workers.OpFallback:           workerCounter("compression_fallback_streak", false),
		workers.OpIneffective:        workerCounter("compression_ineffective_count", false),
		workers.OpRecovery:           workerCounter("compression_recovery_deadline", true),
		workers.OpWatermark:          workerWatermark,
		workers.OpReopen:             s.workerReopen,
		workers.OpBoundary:           workerBoundary,
		workers.OpTurnCleanup:        workerTurnCleanup,
		workers.OpCompressionContext: s.workerLineageContext,
		workers.OpCompressionLineage: workerLineage,
		workers.OpCompressionHistory: workerHistory,
		workers.OpCompressionArchive: s.workerArchive,
		workers.OpCompressionPublish: s.workerPublish,
		workers.OpCompressionAppend:  s.workerCompressionAppend,
	}
}

// leaseLongest and leaseShortest bound the allowed lock or lease TTL in seconds.
const (
	leaseShortest = 0.1
	leaseLongest  = 3600.0
)

// workerLock returns compression.lock.acquire, or compression.lock.renew when renew is true. Payload requires identity text "holder" and
// accepts "ttl_seconds" in [0.1, 3600] (default workers.LeaseTTL). Acquire clears expired locks or locks from dead processes and takes the
// summary lock if free (preserving a live same-holder expiry), and renew updates the holder's lock expiry. Returns {"value": <acquired>}.
func (s *store) workerLock(renew bool) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		if err := compressionKeys(payload, []string{"holder"}, "ttl_seconds"); err != nil {
			return nil, err
		}
		holder, err := compressionText("holder", payload.Value("holder"))
		if err != nil {
			return nil, err
		}
		ttl := workers.LeaseTTL
		if value, sent := payload.Get("ttl_seconds"); sent {
			if ttl, err = compressionLease("ttl_seconds", value); err != nil {
				return nil, err
			}
		}
		at := now()
		if renew {
			moved, err := anyChanged(tx.ExecContext(ctx, `UPDATE compression_locks SET expires_at = ? WHERE session_id = ? AND holder = ?`, at+ttl,
				session, holder))
			if err != nil {
				return nil, err
			}
			return map[string]any{"value": moved}, nil
		}
		judge := s.judge()
		claim, err := claimLease(ctx, tx, "compression_locks", "session_id", session, holder, at, at+ttl,
			func(held string, until float64) bool { return lockExpired(until, at) || judge.dead(held) })
		if err != nil {
			return nil, err
		}
		return map[string]any{"value": claim.won}, nil
	}
}

// workerLockHolder implements compression.lock.holder: takes an empty payload and returns {"value": <active summary lock holder or null>}.
func workerLockHolder(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	var holder string
	err := tx.QueryRowContext(ctx, `SELECT holder FROM compression_locks WHERE session_id = ? AND expires_at >= ?`, session, now()).Scan(&holder)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return map[string]any{"value": nil}, nil
	case err != nil:
		return nil, err
	}
	return map[string]any{"value": holder}, nil
}

// workerLockCleanup implements compression.cleanup: deletes holder's summary lock on target when target is readable and shares the
// session's turn lease key (otherwise permission_denied). Returns {"value": null}.
func workerLockCleanup(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	target, holder, err := cleanupRequest(ctx, tx, session, payload)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM compression_locks WHERE session_id = ? AND holder = ?`, target, holder); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerTurnCleanup implements turn.cleanup: validates {"target", "holder"} like compression.cleanup and deletes holder's turn lease on
// the session's conversation. Returns {"released": true}.
func workerTurnCleanup(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	_, holder, err := cleanupRequest(ctx, tx, session, payload)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_turn_leases WHERE conversation_id = `+leaseKey+` AND holder = ?`, session, session,
		holder); err != nil {
		return nil, err
	}
	return map[string]any{"released": true}, nil
}

// cleanupRequest validates {"target", "holder"} as identity text (invalid_params otherwise) and ensures target is readable and shares the
// session's turn lease key (permission_denied otherwise).
func cleanupRequest(ctx context.Context, q querier, session string, payload *jsonx.Object) (string, string, error) {
	if err := compressionKeys(payload, []string{"target", "holder"}); err != nil {
		return "", "", err
	}
	target, err := compressionText("target", payload.Value("target"))
	if err != nil {
		return "", "", err
	}
	holder, err := compressionText("holder", payload.Value("holder"))
	if err != nil {
		return "", "", err
	}
	if err := compressionReadable(ctx, q, session, target); err != nil {
		return "", "", err
	}
	var own, theirs string
	if err := q.QueryRowContext(ctx, `SELECT `+leaseKey+`, `+leaseKey, session, session, target, target).Scan(&own, &theirs); err != nil {
		return "", "", err
	}
	if own != theirs {
		return "", "", fault.Refuse(fault.ReasonPermissionDenied, "target", "target belongs to another conversation")
	}
	return target, holder, nil
}

// workerCooldownRecord implements compression.cooldown.record: updates cooldown_until to max(stored, sent) and replaces the error text,
// then returns {"value": null}.
func workerCooldownRecord(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"cooldown_until", "error"}); err != nil {
		return nil, err
	}
	deadline := payload.Value("cooldown_until")
	if _, ok := compressionNumber(deadline); !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "cooldown_until", "cooldown deadline is not a finite number")
	}
	failure, err := optionalText("error", payload.Value("error"))
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET compression_failure_cooldown_until = CASE WHEN compression_failure_cooldown_until IS NOT NULL
		AND compression_failure_cooldown_until > ?1 THEN compression_failure_cooldown_until ELSE ?1 END, compression_failure_error = ?2 WHERE id = ?3`,
		deadline, failure, session); err != nil {
		return nil, err
	}
	return map[string]any{"value": nil}, nil
}

// workerCooldownRestore implements compression.cooldown.restore: restores {"snapshot": {"session_exists", "cooldown_until", "error"}} and
// verifies the written values by reading them back. Refuses with workers.CooldownAbsentText or workers.CooldownMismatchText on mismatch.
func workerCooldownRestore(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"snapshot"}); err != nil {
		return nil, err
	}
	snapshot, ok := payload.Value("snapshot").(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "snapshot", "snapshot is not a JSON object")
	}
	if err := compressionKeys(snapshot, []string{"session_exists", "cooldown_until", "error"}); err != nil {
		return nil, err
	}
	exists, ok := snapshot.Value("session_exists").(bool)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "session_exists", "session_exists is not a bool")
	}
	if !exists {
		return nil, fault.CooldownRestoreRefused(session, workers.CooldownAbsentText)
	}
	return restoreCooldown(ctx, tx, session, snapshot.Value("cooldown_until"), snapshot.Value("error"))
}

// workerCooldownClear implements compression.cooldown.clear: clears the session's cooldown deadline and error text.
func workerCooldownClear(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	return restoreCooldown(ctx, tx, session, nil, nil)
}

// restoreCooldown writes a cooldown deadline and error onto the session and verifies them with a read-back. Refuses invalid_params for
// bad types and fault.CooldownRestoreRefused if the session is missing or read-back differs.
func restoreCooldown(ctx context.Context, tx *sql.Tx, session string, deadline, failure any) (any, error) {
	if deadline != nil {
		if _, ok := compressionNumber(deadline); !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "cooldown_until", "cooldown deadline is not a finite number")
		}
	}
	text, err := optionalText("error", failure)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET compression_failure_cooldown_until = ?, compression_failure_error = ? WHERE id = ?`,
		deadline, text, session); err != nil {
		return nil, err
	}
	var until sql.NullFloat64
	var stored sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT compression_failure_cooldown_until, compression_failure_error FROM sessions WHERE id = ?`, session).
		Scan(&until, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fault.CooldownRestoreRefused(session, workers.CooldownMismatchText)
	}
	if err != nil {
		return nil, err
	}
	same := until.Valid == (deadline != nil) && stored.Valid == (text != nil)
	if same && deadline != nil {
		same = sameNumber(deadline, until.Float64)
	}
	if same && text != nil {
		same = stored.String == *text
	}
	if !same {
		return nil, fault.CooldownRestoreRefused(session, workers.CooldownMismatchText)
	}
	return map[string]any{"value": nil}, nil
}

// sameNumber reports whether stored matches sent exactly, catching int64 values that float64 cannot represent exactly.
func sameNumber(sent any, stored float64) bool {
	switch n := sent.(type) {
	case int64:
		return float64(n) == stored && stored >= math.MinInt64 && stored < math.MaxInt64 && int64(stored) == n
	case float64:
		return n == stored
	}
	return false
}

// workerCounter returns an operation that writes column from payload {"value"}. Counts require int64 >= 0; deadlines require null or a
// finite number. Returns {"value": null}.
func workerCounter(column string, deadline bool) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		if err := compressionKeys(payload, []string{"value"}); err != nil {
			return nil, err
		}
		value := payload.Value("value")
		if deadline {
			if _, ok := compressionNumber(value); value != nil && !ok {
				return nil, fault.Refuse(fault.ReasonInvalidParams, "value", "recovery deadline must be null or a finite number")
			}
		} else if _, ok := compressionCount(value); !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "value", "count must be a non-negative integer")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+column+` = ? WHERE id = ?`, value, session); err != nil {
			return nil, err
		}
		return map[string]any{"value": nil}, nil
	}
}

// workerWatermark implements compression.watermark: returns {"value": <newest active message id, or 0>}.
func workerWatermark(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	var watermark int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM messages WHERE session_id = ? AND active = 1`, session).
		Scan(&watermark); err != nil {
		return nil, err
	}
	return map[string]any{"value": watermark}, nil
}

// workerReopen implements compression.reopen: reopens the session if closed by compression with no continuation and no active summary lock
// (clearing expired or dead-process locks like ReopenOrphan). Returns {"value": <reopened>}.
func (s *store) workerReopen(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	// Reclaim locks owned by dead processes, matching ReopenOrphan (endedLockHolder).
	var holder, ended string
	switch err := tx.QueryRowContext(ctx, `SELECT holder FROM compression_locks WHERE session_id = ?`, session).Scan(&holder); {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return nil, err
	case !s.holderLives(holder):
		ended = holder
	}
	reopened, err := s.reopenOrphan(ctx, tx, session, ended)
	if err != nil {
		return nil, err
	}
	return map[string]any{"value": reopened}, nil
}

// workerBoundary implements compression.boundary: validates {"session_key", "source"} against the session's routing key and surface
// (null matches an empty routing key), returning {"value": <conversation generation or null>}.
func workerBoundary(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"session_key", "source"}); err != nil {
		return nil, err
	}
	var key, label string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(session_key, ''), COALESCE(NULLIF(surface, ''), source) FROM sessions WHERE id = ?`,
		session).Scan(&key, &label); err != nil {
		return nil, err
	}
	sentKey, keyed := payload.Value("session_key").(string)
	if payload.Value("session_key") == nil {
		sentKey, keyed = "", true
	}
	sentLabel, labelled := payload.Value("source").(string)
	if !keyed || !labelled || sentKey != key || sentLabel != label {
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "session_key", "chat does not match the session")
	}
	key, label = strings.TrimSpace(key), strings.TrimSpace(label)
	if key == "" || label == "" {
		return map[string]any{"value": nil}, nil
	}
	var generation int64
	err := tx.QueryRowContext(ctx, `SELECT generation FROM conversation_generations WHERE source = ? AND session_key = ?`, label, key).
		Scan(&generation)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return map[string]any{"value": nil}, nil
	case err != nil:
		return nil, err
	case generation <= 0:
		return map[string]any{"value": nil}, nil
	}
	return map[string]any{"value": generation}, nil
}

// workerLineageContext implements compression.context: reads {"target"} if readable and returns workers.SessionContext with the session
// record, stored system prompt, tool list, and compression state (compressionState).
func (s *store) workerLineageContext(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"target"}); err != nil {
		return nil, err
	}
	target, err := readTarget(ctx, tx, session, payload)
	if err != nil {
		return nil, err
	}
	record, err := get(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	s.owners(record)
	var prompt, tools string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.prompt, ''), COALESCE(t.prompt, s.tool_names, '') FROM sessions s
		LEFT JOIN system_prompts p ON p.hash = s.system_prompt_hash LEFT JOIN system_prompts t ON t.hash = s.tools_hash WHERE s.id = ?`, target).
		Scan(&prompt, &tools); err != nil {
		return nil, err
	}
	state, err := compressionState(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	return workers.SessionContext{Session: record, SystemPrompt: prompt, Tools: tools, Compression: state}, nil
}

// compressionState reads a session's stored cooldown deadline and error, fallback/ineffective/overload counters, and recovery deadline.
func compressionState(ctx context.Context, q querier, id string) (workers.CompressionState, error) {
	var state workers.CompressionState
	var until, recovery sql.NullFloat64
	var failure sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT compression_failure_cooldown_until, compression_failure_error, compression_fallback_streak,
		compression_ineffective_count, compression_overload_streak, compression_recovery_deadline FROM sessions WHERE id = ?`, id).
		Scan(&until, &failure, &state.Fallback, &state.Ineffective, &state.Overload, &recovery); err != nil {
		return state, err
	}
	if until.Valid {
		state.CooldownUntil = &until.Float64
	}
	if failure.Valid {
		state.CooldownError = &failure.String
	}
	if recovery.Valid {
		state.Recovery = &recovery.Float64
	}
	return state, nil
}

// workerLineage implements compression.lineage: returns workers.LineageView for a readable {"target"} (readable sessions, compression
// lineage, root, tip, resume target, declared scope, and tool rotation root).
func workerLineage(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"target"}); err != nil {
		return nil, err
	}
	target, err := readTarget(ctx, tx, session, payload)
	if err != nil {
		return nil, err
	}
	readable, err := readableFrom(ctx, tx, session)
	if err != nil {
		return nil, err
	}
	view := workers.LineageView{Readable: readable}
	if view.Lineage, err = compressionLineage(ctx, tx, target); err != nil {
		return nil, err
	}
	ancestry, err := ancestryOf(ctx, tx, target)
	if err != nil {
		return nil, err
	}
	view.Root = ancestry[0]
	if view.Tip, err = tipOn(ctx, tx, target); err != nil {
		return nil, err
	}
	if view.Resume, err = resumeFrom(ctx, tx, target); err != nil {
		return nil, err
	}
	if view.Fork, view.Source, err = declaredScope(ctx, tx, target); err != nil {
		return nil, err
	}
	if view.ToolRoot, err = toolRotationRoot(ctx, tx, target); err != nil {
		return nil, err
	}
	return view, nil
}

// workerHistory implements compression.history: validates {"target"} readability and five boolean flags for workers.HistoryRead, returning
// workers.History from historyRows.
func workerHistory(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	switches := []string{"include_ancestors", "include_inactive", "repair_alternation", "include_row_ids", "include_compacted"}
	if err := compressionKeys(payload, append([]string{"target"}, switches...)); err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, key := range switches {
		on, ok := payload.Value(key).(bool)
		if !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, key, "flag must be a bool")
		}
		set[key] = on
	}
	target, err := readTarget(ctx, tx, session, payload)
	if err != nil {
		return nil, err
	}
	messages, err := historyRows(ctx, tx, workers.HistoryRead{Target: target, Ancestors: set["include_ancestors"], Inactive: set["include_inactive"],
		Repair: set["repair_alternation"], RowIDs: set["include_row_ids"], Compacted: set["include_compacted"]})
	if err != nil {
		return nil, err
	}
	return workers.History{Messages: messages}, nil
}

// readTarget extracts "target" from payload and verifies readability via compressionReadable.
func readTarget(ctx context.Context, q querier, session string, payload *jsonx.Object) (string, error) {
	target, err := compressionText("target", payload.Value("target"))
	if err != nil {
		return "", err
	}
	return target, compressionReadable(ctx, q, session, target)
}

// compressionReadable returns permission_denied if target is outside the session's readable ancestry and compression chain, excluding
// sibling branches and unrelated trees.
func compressionReadable(ctx context.Context, q querier, session, target string) error {
	readable, err := readableFrom(ctx, q, session)
	if err != nil {
		return err
	}
	if !slices.Contains(readable, target) {
		return fault.Refuse(fault.ReasonPermissionDenied, "target", "target is outside the session lineage")
	}
	return nil
}

// readableFrom returns the session's root-to-session ancestry followed by its session-to-tip compression chain (session appears twice).
func readableFrom(ctx context.Context, q querier, session string) ([]string, error) {
	ancestry, err := ancestryOf(ctx, q, session)
	if err != nil {
		return nil, err
	}
	chain, err := chainFrom(ctx, q, session)
	if err != nil {
		return nil, err
	}
	return append(ancestry, chain...), nil
}

// ancestryOf walks parent_session_id up to sessions.ChainLimit hops without cycles and returns [root, ..., id]. Unknown or empty IDs
// return []string{id}.
func ancestryOf(ctx context.Context, q querier, id string) ([]string, error) {
	var chain []string
	for current := id; current != "" && len(chain) < sessions.ChainLimit && !slices.Contains(chain, current); {
		chain = append(chain, current)
		var parent string
		err := q.QueryRowContext(ctx, `SELECT COALESCE(parent_session_id, '') FROM sessions WHERE id = ?`, current).Scan(&parent)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		current = parent
	}
	if len(chain) == 0 {
		return []string{id}, nil
	}
	slices.Reverse(chain)
	return chain, nil
}

// resumeFrom walks from the compression chain tip down the latest-started continuations up to sessions.ChainLimit hops, returning the
// deepest session that contains any message (or tip if absent).
func resumeFrom(ctx context.Context, q querier, id string) (string, error) {
	tip, err := tipOn(ctx, q, id)
	if err != nil {
		return "", err
	}
	best := ""
	seen := map[string]bool{tip: true}
	current := tip
	for range sessions.ChainLimit {
		var held int
		switch err := q.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE session_id = ? LIMIT 1`, current).Scan(&held); {
		case err == nil:
			best = current
		case !errors.Is(err, sql.ErrNoRows):
			return "", err
		}
		var next string
		err := q.QueryRowContext(ctx, `SELECT id FROM sessions WHERE parent_session_id = ? AND relation = ? ORDER BY started_at DESC, id DESC LIMIT 1`,
			current, sessions.RelationContinuation).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		if seen[next] {
			break
		}
		seen[next] = true
		current = next
	}
	if best == "" {
		return tip, nil
	}
	return best, nil
}

// toolSurface identifies sessions created by a tool execution.
const toolSurface = "tool"

// toolRotationRoot climbs compression continuations on toolSurface up to sessions.ChainLimit hops while parent sessions ended via
// compression on toolSurface, returning id itself otherwise.
func toolRotationRoot(ctx context.Context, q querier, id string) (string, error) {
	current := id
	seen := map[string]bool{id: true}
	for range sessions.ChainLimit {
		var surface, parent, relation string
		err := q.QueryRowContext(ctx, `SELECT surface, COALESCE(parent_session_id, ''), relation FROM sessions WHERE id = ?`, current).
			Scan(&surface, &parent, &relation)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		if surface != toolSurface || parent == "" || seen[parent] || relation != sessions.RelationContinuation {
			break
		}
		var parentSurface, reason string
		err = q.QueryRowContext(ctx, `SELECT surface, COALESCE(end_reason, '') FROM sessions WHERE id = ?`, parent).Scan(&parentSurface, &reason)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		if parentSurface != toolSurface || reason != sessions.EndCompression {
			break
		}
		seen[parent] = true
		current = parent
	}
	return current, nil
}

// declaredScope returns whether the session is a fork (sessions.Forked) and its trimmed surface label, or (false, "") if absent.
func declaredScope(ctx context.Context, q querier, id string) (bool, string, error) {
	var relation, surface string
	err := q.QueryRowContext(ctx, `SELECT relation, surface FROM sessions WHERE id = ?`, id).Scan(&relation, &surface)
	if errors.Is(err, sql.ErrNoRows) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return sessions.Forked(&sessionsv1.Session{Relation: relation}), strings.TrimSpace(surface), nil
}

// historyRows loads messages for Target (or its resumeLineage when Ancestors is true) using the Display/All/Model or
// generationRows mode used by Conversation reads. Clears message IDs unless RowIDs is true and repairs role order when Repair is true.
func historyRows(ctx context.Context, q querier, read workers.HistoryRead) ([]*sessionsv1.Message, error) {
	ids := []string{read.Target}
	if read.Ancestors {
		lineage, err := resumeLineage(ctx, q, read.Target)
		if err != nil {
			return nil, err
		}
		if len(lineage) > 0 {
			ids = lineage
		}
	}
	var out []*sessionsv1.Message
	var err error
	switch {
	case read.Compacted && read.Inactive:
		out, err = generationRows(ctx, q, ids)
	case read.Compacted:
		out, err = replayRows(ctx, q, ids, sessions.Display)
	case read.Inactive:
		out, err = replayRows(ctx, q, ids, sessions.All)
	default:
		out, err = replayRows(ctx, q, ids, sessions.Model)
	}
	if err != nil {
		return nil, err
	}
	if !read.RowIDs {
		for _, m := range out {
			m.Id = 0
		}
	}
	if read.Repair {
		out = alternated(out)
	}
	return out, nil
}

// generationRows loads all rows across ids in display order, folding multiple generations per message UID via foldGenerations and applying
// loadedView and unmarked.
func generationRows(ctx context.Context, q querier, ids []string) ([]*sessionsv1.Message, error) {
	listed, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// Select matching IDs via the session index first so multi-session rows return in id order without a temporary b-tree sort.
	rows, err := placedRows(ctx, q, `SELECT `+placedColumns+` FROM messages WHERE id IN (SELECT id FROM messages WHERE session_id IN
		(SELECT value FROM json_each(?))) ORDER BY id`, string(listed))
	if err != nil {
		return nil, err
	}
	var out []*sessionsv1.Message
	for _, row := range foldGenerations(rows) {
		out = append(out, row.Message)
	}
	loadedView(out)
	unmarked(out)
	return out, nil
}

// latestCopies scans (session_id, messageColumns...) rows in id order. When fold is true, messages copied into continuations retain only
// the rows from the latest session in ids containing their UID.
func latestCopies(rows *sql.Rows, ids []string, fold bool) ([]*sessionsv1.Message, error) {
	defer rows.Close()
	type scanned struct {
		at      int
		message *sessionsv1.Message
	}
	var all []scanned
	latest := map[string]int{}
	for rows.Next() {
		var session string
		m, err := scanMessage(prefixed{rows: rows, first: &session})
		if err != nil {
			return nil, err
		}
		at := slices.Index(ids, session)
		all = append(all, scanned{at: at, message: m})
		latest[m.GetUid()] = max(latest[m.GetUid()], at)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]*sessionsv1.Message, 0, len(all))
	for _, row := range all {
		if fold && row.at < latest[row.message.GetUid()] {
			continue
		}
		out = append(out, row.message)
	}
	return out, nil
}

// prefixed scans a SQL row by binding its first column to first and the remaining columns to dest.
type prefixed struct {
	rows  *sql.Rows
	first any
}

func (p prefixed) Scan(dest ...any) error {
	return p.rows.Scan(append([]any{p.first}, dest...)...)
}

// foldGenerations collapses generations per UID into a single display row at the UID's lowest slot, excluding model-only rows and preferring
// active or newer rows (outshows).
func foldGenerations(rows []placedRow) []placedRow {
	type message struct {
		best  placedRow
		held  bool
		place int64
	}
	byUID := map[string]*message{}
	var uids []string
	for _, row := range rows {
		uid := row.Message.GetUid()
		at, ok := byUID[uid]
		if !ok {
			at = &message{place: row.Slot}
			byUID[uid] = at
			uids = append(uids, uid)
		}
		at.place = min(at.place, row.Slot)
		if row.Message.GetModelOnly() {
			continue
		}
		if !at.held || outshows(row.Message, at.best.Message) {
			at.best, at.held = row, true
		}
	}
	var out []placedRow
	for _, uid := range uids {
		if at := byUID[uid]; at.held {
			out = append(out, placedRow{Message: at.best.Message, Slot: at.place})
		}
	}
	slices.SortStableFunc(out, func(a, b placedRow) int {
		switch {
		case a.Slot < b.Slot:
			return -1
		case a.Slot > b.Slot:
			return 1
		}
		return 0
	})
	return out
}

// supersededFinishes lists assistant finish reasons replaced completely by an adjacent later assistant message.
var supersededFinishes = []string{"verification_required", "verify_hook_continue"}

// alternated normalizes role alternation in four passes: merge consecutive assistant messages, drop unmatched tool results, prune
// unanswered tool calls, and merge plain consecutive user messages. Dropped or rewritten rows record their DB IDs (keepAbsorbed) and
// clear Version when message content changes.
func alternated(messages []*sessionsv1.Message) []*sessionsv1.Message {
	messages = mergeAssistants(messages)
	messages = dropStrayResults(messages)
	messages = pruneUnanswered(messages)
	return mergeUsers(messages)
}

// mergeAssistants merges consecutive assistant messages by appending tool calls, joining text on newlines, and filling empty reasoning.
// Messages with supersededFinishes are replaced completely by the following assistant message.
func mergeAssistants(messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range messages {
		if len(out) == 0 || out[len(out)-1].GetRole() != sessionsv1.Role_ROLE_ASSISTANT || m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT {
			out = append(out, m)
			continue
		}
		prev := out[len(out)-1]
		if slices.Contains(supersededFinishes, prev.GetFinishReason()) {
			countRetired(m, prev)
			keepAbsorbed(m, prev, false)
			out[len(out)-1] = m
			continue
		}
		countRetired(prev, m)
		keepOwnRow(prev)
		keepAbsorbed(prev, m, joinAssistant(prev, m))
	}
	return out
}

// joinAssistant merges m into prev and reports whether m's content was incorporated into prev. Text with media is not joined unless
// prev is empty.
func joinAssistant(prev, m *sessionsv1.Message) bool {
	callsChanged := len(m.GetToolCalls()) > 0
	if callsChanged {
		prev.ToolCalls = append(prev.ToolCalls, m.GetToolCalls()...)
	}
	rewritten := false
	kept := m.GetText() == "" && len(m.GetMedia()) == 0
	switch {
	case len(prev.GetMedia()) == 0 && len(m.GetMedia()) == 0:
		var parts []string
		for _, text := range []string{strings.TrimSpace(prev.GetText()), strings.TrimSpace(m.GetText())} {
			if text != "" {
				parts = append(parts, text)
			}
		}
		joined := strings.Join(parts, "\n")
		rewritten, kept = joined != prev.GetText(), true
		prev.Text = joined
	case prev.GetText() == "" && len(prev.GetMedia()) == 0:
		prev.Text, prev.Media = m.GetText(), m.GetMedia()
		rewritten, kept = true, true
	}
	carried := prev.GetReasoning() == "" && m.GetReasoning() != ""
	if carried {
		prev.Reasoning = m.GetReasoning()
	}
	if rewritten {
		prev.Sent = ""
	}
	if rewritten || callsChanged || carried {
		prev.Version = ""
	}
	return kept
}

// dropStrayResults removes tool results that do not match an earlier unanswered tool call in the current assistant run (reset at user or
// assistant messages), matching each call once across normalized ID spellings.
func dropStrayResults(messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out, leading []*sessionsv1.Message
	known := map[string]int{}
	matched := map[int]bool{}
	group := 0
	for _, m := range messages {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_USER:
			known, matched = map[string]int{}, map[int]bool{}
			if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				for _, call := range m.GetToolCalls() {
					spellings := callSpellings(call.GetId())
					for _, spelling := range spellings {
						if _, taken := known[spelling]; !taken {
							known[spelling] = group
						}
					}
					if len(spellings) > 0 {
						group++
					}
				}
			}
		case sessionsv1.Role_ROLE_TOOL:
			spellings := callSpellings(m.GetToolCallId())
			answers := -1
			for _, spelling := range spellings {
				if at, ok := known[spelling]; ok && !matched[at] && (answers < 0 || at < answers) {
					answers = at
				}
			}
			if len(spellings) > 0 && answers < 0 {
				out, leading = retireDropped(out, leading, m)
				continue
			}
			if answers >= 0 {
				matched[answers] = true
			}
		}
		out = append(out, m)
	}
	return retireLeading(out, leading)
}

// pruneUnanswered removes tool calls from each assistant message missing matching following tool results, dropping empty messages with
// no text, reasoning, media, carriers, or attachments.
func pruneUnanswered(messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out, leading []*sessionsv1.Message
	for i, m := range messages {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || len(m.GetToolCalls()) == 0 {
			out = append(out, m)
			continue
		}
		answered := map[string]bool{}
		for _, follower := range messages[i+1:] {
			if follower.GetRole() != sessionsv1.Role_ROLE_TOOL {
				break
			}
			for _, spelling := range callSpellings(follower.GetToolCallId()) {
				answered[spelling] = true
			}
		}
		var kept []*sessionsv1.ToolCall
		for _, call := range m.GetToolCalls() {
			if slices.ContainsFunc(callSpellings(call.GetId()), func(spelling string) bool { return answered[spelling] }) {
				kept = append(kept, call)
			}
		}
		if len(kept) != len(m.GetToolCalls()) {
			if len(kept) == 0 && !sayable(m) {
				out, leading = retireDropped(out, leading, m)
				continue
			}
			m.ToolCalls, m.Version = kept, ""
		}
		out = append(out, m)
	}
	return retireLeading(out, leading)
}

// sayable reports whether the message has non-tool-call content (text, reasoning, media, carriers, or attachments).
func sayable(m *sessionsv1.Message) bool {
	return strings.TrimSpace(m.GetText()) != "" || m.GetReasoning() != "" || len(m.GetMedia()) > 0 || len(m.GetCarriers()) > 0 ||
		len(m.GetAttachments()) > 0
}

// mergeUsers merges consecutive plain user messages without media or attachments (excluding summary carriers, steer rows, and mismatched
// observed flags) by joining text with a blank line.
func mergeUsers(messages []*sessionsv1.Message) []*sessionsv1.Message {
	plain := func(m *sessionsv1.Message) bool { return len(m.GetMedia()) == 0 && len(m.GetAttachments()) == 0 }
	var out []*sessionsv1.Message
	for _, m := range messages {
		var prev *sessionsv1.Message
		if len(out) > 0 {
			prev = out[len(out)-1]
		}
		if prev == nil || prev.GetRole() != sessionsv1.Role_ROLE_USER || m.GetRole() != sessionsv1.Role_ROLE_USER || prev.GetSummary() ||
			prev.GetDisplay() == steerDisplay || !plain(prev) || !plain(m) || prev.GetObserved() != m.GetObserved() {
			out = append(out, m)
			continue
		}
		before, merged := prev.GetText(), m.GetText()
		if before != "" && merged != "" {
			merged = before + "\n\n" + merged
		} else if before != "" {
			merged = before
		}
		sent := prev.GetSent() != ""
		if (prev.GetVersion() != "" || prev.GetMerged() > 0) && m.GetVersion() != "" {
			prev.Merged = max(prev.GetMerged(), 1) + 1
		} else {
			prev.Merged = 0
		}
		prev.Text, prev.Sent = merged, ""
		if prev.GetDisplay() != "" && m.GetDisplay() == "" {
			marker := prev.GetId()
			prev.Display = ""
			if m.GetId() != 0 {
				if marker > 0 && !slices.Contains(prev.AbsorbedIds, marker) {
					prev.AbsorbedIds = append(prev.AbsorbedIds, marker)
				}
				prev.Id = m.GetId()
			}
			prev.Version = ""
		}
		if merged != before || sent {
			prev.Version = ""
		}
		keepAbsorbed(prev, m, true)
	}
	return out
}

// steerDisplay marks user rows injected to steer an active turn.
const steerDisplay = "steer"

// retireDropped attaches a dropped message's row metadata to the preceding retained message, or queues it in leading if absent.
func retireDropped(out, leading []*sessionsv1.Message, dropped *sessionsv1.Message) ([]*sessionsv1.Message, []*sessionsv1.Message) {
	if len(out) == 0 {
		return out, append(leading, dropped)
	}
	countRetired(out[len(out)-1], dropped)
	keepAbsorbed(out[len(out)-1], dropped, false)
	return out, leading
}

// retireLeading attaches leading dropped messages' row metadata to the first retained message.
func retireLeading(out, leading []*sessionsv1.Message) []*sessionsv1.Message {
	if len(out) == 0 {
		return out
	}
	for _, dropped := range leading {
		countRetired(out[0], dropped)
		keepAbsorbed(out[0], dropped, false)
	}
	return out
}

// standsForRows reports whether the message corresponds to stored rows via Version or Unnamed count.
func standsForRows(m *sessionsv1.Message) bool {
	return m.GetVersion() != "" || m.GetUnnamed() > 0
}

// retiredRow captures the fields used during compaction to match m against stored rows.
func retiredRow(m *sessionsv1.Message, own bool) *sessionsv1.Retired {
	var ids []string
	for _, call := range m.GetToolCalls() {
		ids = append(ids, call.GetId())
	}
	return &sessionsv1.Retired{Role: m.GetRole(), Text: m.GetText(), CallId: m.GetToolCallId(), CallIds: ids, Own: own}
}

// countRetired increments survivor.Unnamed and records retired's matching fields when both represent stored rows and retired has no ID.
func countRetired(survivor, retired *sessionsv1.Message) {
	if !standsForRows(survivor) || !standsForRows(retired) || retired.GetId() != 0 {
		return
	}
	survivor.Unnamed++
	if !slices.ContainsFunc(retired.GetRetired(), (*sessionsv1.Retired).GetOwn) {
		survivor.Retired = append(survivor.Retired, retiredRow(retired, false))
	}
}

// keepOwnRow snapshots survivor's original fields in Retired before a merge overwrites its text when it has no DB ID.
func keepOwnRow(survivor *sessionsv1.Message) {
	if survivor.GetVersion() != "" && survivor.GetId() == 0 && !slices.ContainsFunc(survivor.GetRetired(), (*sessionsv1.Retired).GetOwn) {
		survivor.Retired = append(survivor.Retired, retiredRow(survivor, true))
	}
}

// keepAbsorbed transfers dropped's DB IDs, retired row metadata, and (when folded is true) UIDs onto survivor.
func keepAbsorbed(survivor, dropped *sessionsv1.Message, folded bool) {
	for _, id := range append([]int64{dropped.GetId()}, dropped.GetAbsorbedIds()...) {
		if id > 0 && id != survivor.GetId() && !slices.Contains(survivor.AbsorbedIds, id) {
			survivor.AbsorbedIds = append(survivor.AbsorbedIds, id)
		}
	}
	survivor.Unnamed += dropped.GetUnnamed()
	for _, row := range dropped.GetRetired() {
		survivor.Retired = append(survivor.Retired, &sessionsv1.Retired{Role: row.GetRole(), Text: row.GetText(), CallId: row.GetCallId(),
			CallIds: slices.Clone(row.GetCallIds())})
	}
	if !folded {
		return
	}
	for _, uid := range append([]string{dropped.GetUid()}, dropped.GetAbsorbed()...) {
		if uid != "" && uid != survivor.GetUid() && !slices.Contains(survivor.Absorbed, uid) {
			survivor.Absorbed = append(survivor.Absorbed, uid)
		}
	}
}

// workerArchive implements compression.archive: executes in-place compaction (compactTx) after validating the payload, active summary lock
// holder (fault.CompressionInProgress), and CAS rows (fault.HeldRowRewritten). Returns workers.ArchiveResult.
func (s *store) workerArchive(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"messages", "model_config_patch", "watermark", "lock_holder", "tail_count"}, "carried_messages",
		"covered_ids", "unresolved_held", "held_for_cas"); err != nil {
		return nil, err
	}
	messages, err := compressionRows(ctx, tx, session, payload.Value("messages"))
	if err != nil {
		return nil, err
	}
	var carried []*sessionsv1.Message
	if value := payload.Value("carried_messages"); jsonx.Truthy(value) {
		if carried, err = compressionHeld("carried_messages", value); err != nil {
			return nil, err
		}
	}
	var covered []int64
	if value := payload.Value("covered_ids"); value != nil {
		list, ok := value.([]any)
		if !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "covered_ids", "covered_ids must be a list")
		}
		covered = make([]int64, 0, len(list))
		for _, item := range list {
			id, ok := item.(int64)
			if !ok || id <= 0 {
				return nil, fault.Refuse(fault.ReasonInvalidParams, "covered_ids", "covered_ids entries must be positive integers")
			}
			covered = append(covered, id)
		}
	}
	var unresolved, held []*sessionsv1.Message
	if value := payload.Value("unresolved_held"); value != nil {
		if unresolved, err = compressionHeld("unresolved_held", value); err != nil {
			return nil, err
		}
	}
	if value := payload.Value("held_for_cas"); value != nil {
		if held, err = compressionHeld("held_for_cas", value); err != nil {
			return nil, err
		}
	}
	watermark, err := compressionWatermark("watermark", payload.Value("watermark"))
	if err != nil {
		return nil, err
	}
	holder := ""
	if value := payload.Value("lock_holder"); value != nil {
		if holder, err = compressionText("lock_holder", value); err != nil {
			return nil, err
		}
	}
	patch, err := sidecarPatch(payload.Value("model_config_patch"))
	if err != nil {
		return nil, err
	}
	tail, ok := compressionCount(payload.Value("tail_count"))
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "tail_count", "tail_count must be a non-negative integer")
	}
	if holder != "" {
		owned, err := summaryLockHeld(ctx, tx, session, holder)
		if err != nil {
			return nil, err
		}
		if !owned {
			return nil, fault.CompressionInProgress(session)
		}
	}
	changed, err := rewrittenRows(ctx, tx, session, held)
	if err != nil {
		return nil, err
	}
	if len(changed) > 0 {
		return nil, fault.HeldRowRewritten(session)
	}
	through := int64(math.MaxInt64)
	if watermark != nil {
		through = *watermark
	}
	if err := s.compactTx(ctx, tx, compaction{session: session, through: through, messages: messages, patch: patch, holder: holder,
		tail: int(tail), carried: carried, covered: covered, unresolved: unresolved}); err != nil {
		return nil, err
	}
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 1`, session).Scan(&active); err != nil {
		return nil, err
	}
	return workers.ArchiveResult{Value: active, Annotations: workers.Annotations(messages)}, nil
}

// lineageMarkers lists model_config keys inherited from parent sessions. Compression publications cannot alter their values.
var lineageMarkers = []string{"_branched_from", "_delegate_from", "_reset_from"}

// workerPublish implements compression.publish: validates publication parameters, parent invariants, child ID availability, and an active
// execution, then creates the continuation (continueTx), transfers the execution and active admission lineages, and returns
// workers.PublishResult.
func (s *store) workerPublish(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"child_session_id", "source", "messages", "model", "model_config", "system_prompt", "cwd",
		"profile_name", "compression_lock_holder", "require_compression_lease", "require_lease_refresh", "lease_ttl_seconds", "watermark",
		"watermark_ceiling"}); err != nil {
		return nil, err
	}
	child, err := compressionText("child_session_id", payload.Value("child_session_id"))
	if err != nil {
		return nil, err
	}
	holder, err := compressionText("compression_lock_holder", payload.Value("compression_lock_holder"))
	if err != nil {
		return nil, err
	}
	watermark, err := compressionWatermark("watermark", payload.Value("watermark"))
	if err != nil {
		return nil, err
	}
	ceiling, err := compressionWatermark("watermark_ceiling", payload.Value("watermark_ceiling"))
	if err != nil {
		return nil, err
	}
	lease, leased := payload.Value("require_compression_lease").(bool)
	refresh, refreshed := payload.Value("require_lease_refresh").(bool)
	if !leased || !lease || !refreshed {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "require_compression_lease", "require_compression_lease must be true and require_lease_refresh must be a bool")
	}
	ttl, err := compressionLease("lease_ttl_seconds", payload.Value("lease_ttl_seconds"))
	if err != nil {
		return nil, err
	}
	messages, err := compressionRows(ctx, tx, session, payload.Value("messages"))
	if err != nil {
		return nil, err
	}
	parent, err := get(ctx, tx, session)
	if err != nil {
		return nil, err
	}
	for _, facet := range []struct{ key, own string }{{"source", parent.GetSurface()}, {"cwd", parent.GetDirectory()},
		{"profile_name", parent.GetProfile()}} {
		if value := payload.Value(facet.key); value != nil {
			if text, ok := value.(string); !ok || text != facet.own {
				return nil, fault.Refuse(fault.ReasonPermissionDenied, facet.key, "value must match parent session")
			}
		}
	}
	model, err := optionalText("model", payload.Value("model"))
	if err != nil {
		return nil, err
	}
	prompt, err := optionalText("system_prompt", payload.Value("system_prompt"))
	if err != nil {
		return nil, err
	}
	config := map[string]any{}
	if value := payload.Value("model_config"); value != nil {
		object, ok := value.(*jsonx.Object)
		if !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "model_config must be a JSON object")
		}
		for _, key := range object.Keys() {
			config[key] = object.Value(key)
		}
	}
	prior := jsonx.NewObject()
	if raw := strings.TrimSpace(parent.GetModelConfig()); raw != "" {
		if decoded, err := jsonx.DecodeLoose([]byte(raw)); err == nil {
			if object, ok := decoded.(*jsonx.Object); ok {
				prior = object
			}
		}
	}
	for _, key := range lineageMarkers {
		given, named := config[key]
		if named && !jsonx.Equal(given, prior.Value(key)) {
			return nil, fault.Refuse(fault.ReasonPermissionDenied, "model_config", "lineage marker "+key+" must match parent session")
		}
		if value, held := prior.Get(key); held {
			config[key] = value
		}
	}
	var taken int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, child).Scan(&taken); {
	case err == nil:
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "child_session_id", "child session id already exists")
	case !errors.Is(err, sql.ErrNoRows):
		return nil, err
	}
	retired, err := retiredIn(ctx, tx, child)
	if err != nil {
		return nil, err
	}
	if retired {
		return nil, &fault.Retired{Session: child}
	}
	var execution string
	var generation, epoch int64
	err = tx.QueryRowContext(ctx, `SELECT execution_id, generation, owner_epoch FROM worker_executions WHERE session_id = ?
		AND status IN ('registered', 'running') ORDER BY execution_id LIMIT 1`, session).Scan(&execution, &generation, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fault.Refuse(fault.ReasonStaleGeneration, "execution_id", "session has no active writable execution")
	}
	if err != nil {
		return nil, err
	}
	var name string
	if model != nil {
		name = *model
	}
	if _, err := s.continueTx(ctx, tx, publication{parent: session, child: child, messages: messages, model: name, config: config, prompt: prompt,
		holder: holder, lease: lease, refresh: refresh, ttl: time.Duration(ttl * float64(time.Second)), watermark: watermark,
		ceiling: ceiling}); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET runtime_generation = ? WHERE id = ?`, generation, child); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE worker_executions SET session_id = ? WHERE execution_id = ?`, child, execution); err != nil {
		return nil, err
	}
	// Leave admission queue/retry keys unchanged while extending active turn lineages to include the published child.
	if _, err := tx.ExecContext(ctx, `UPDATE admissions SET lineage_json = json_insert(lineage_json, '$[#]', ?) WHERE json_valid(lineage_json)
		AND json_extract(lineage_json, '$[#-1]') = ? AND generation = ? AND owner_epoch = ? AND status IN ('started', 'unknown')`, child, session,
		generation, epoch); err != nil {
		return nil, err
	}
	return workers.PublishResult{Parent: session, Session: child, Annotations: workers.Annotations(messages)}, nil
}

// workerCompressionAppend implements compression.append: validates payload fields and delegates to appendTx with turn lease enforcement
// (fault.TurnLeaseLost) and closed-compression rejection (fault.CompressionClosed). Matches existing session rows by ID via mendRow and
// returns workers.AppendResult with row annotations including lent IDs (lendRows).
func (s *store) workerCompressionAppend(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"messages", "compression_lock_holder", "turn_lease_holder", "turn_lease_ttl_seconds"}); err != nil {
		return nil, err
	}
	messages, err := compressionRows(ctx, tx, session, payload.Value("messages"))
	if err != nil {
		return nil, err
	}
	for _, key := range []string{"compression_lock_holder", "turn_lease_holder"} {
		if value := payload.Value(key); value != nil {
			if _, err := compressionText(key, value); err != nil {
				return nil, err
			}
		}
	}
	ttl, err := compressionLease("turn_lease_ttl_seconds", payload.Value("turn_lease_ttl_seconds"))
	if err != nil {
		return nil, err
	}
	if err := s.check(ctx, tx, session, true); err != nil {
		return nil, err
	}
	lease, _ := payload.Value("turn_lease_holder").(string)
	var done []rowOutcome
	count, err := s.appendTx(ctx, tx, session, messages, appendRules{holder: lease, ttl: ttl, done: &done})
	if err != nil {
		return nil, err
	}
	notes := workers.Annotations(messages)
	if err := lendRows(notes, done); err != nil {
		return nil, err
	}
	return workers.AppendResult{Count: count, Annotations: notes}, nil
}

// compressionRows decodes up to workers.MaxBatch protojson message objects with valid roles and verifies any specified "id" belongs to
// session (permission_denied otherwise).
func compressionRows(ctx context.Context, q querier, session string, value any) ([]*sessionsv1.Message, error) {
	list, ok := value.([]any)
	if !ok || len(list) > workers.MaxBatch {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "messages", "messages must be a list of at most 1000 rows")
	}
	out := make([]*sessionsv1.Message, 0, len(list))
	for _, item := range list {
		m, err := compressionMessage("messages", item)
		if err != nil {
			return nil, err
		}
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_SYSTEM, sessionsv1.Role_ROLE_TOOL:
		default:
			return nil, fault.Refuse(fault.ReasonInvalidParams, "messages", "message role must be user, assistant, system, or tool")
		}
		if _, named := item.(*jsonx.Object).Get("id"); named {
			var found int
			err := q.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE session_id = ? AND id = ?`, session, m.GetId()).Scan(&found)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fault.Refuse(fault.ReasonPermissionDenied, "messages", "message id does not belong to this session")
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// compressionHeld decodes a list of protojson message objects for retained compaction rows.
func compressionHeld(field string, value any) ([]*sessionsv1.Message, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "source messages must be a list")
	}
	out := make([]*sessionsv1.Message, 0, len(list))
	for _, item := range list {
		m, err := compressionMessage(field, item)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// compressionMessage decodes one protojson Message object and rejects negative IDs, negative merge/unnamed counts, or non-positive
// absorbed_ids as invalid_params.
func compressionMessage(field string, value any) (*sessionsv1.Message, error) {
	object, ok := value.(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "row must be a JSON object")
	}
	data, err := object.MarshalJSON()
	if err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "row cannot be marshaled as JSON")
	}
	m := &sessionsv1.Message{}
	if err := protojson.Unmarshal(data, m); err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "row is not a valid message")
	}
	// Validate row metadata invariants used for compaction tracking.
	if m.GetId() < 0 || m.GetMerged() < 0 || m.GetUnnamed() < 0 ||
		slices.ContainsFunc(m.GetAbsorbedIds(), func(id int64) bool { return id <= 0 }) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "row contains a negative id or count, or non-positive absorbed_id")
	}
	return m, nil
}

// sidecarPatch parses model_config_patch as null or a JSON object restricted to workers.Sidecars keys (null values delete keys).
func sidecarPatch(value any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	object, ok := value.(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config_patch", "model_config_patch must be a JSON object")
	}
	patch := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		if !slices.Contains(workers.Sidecars, key) {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config_patch", "patch key is not an allowed compaction sidecar setting")
		}
		patch[key] = object.Value(key)
	}
	return patch, nil
}

// compressionKeys validates that payload includes every required key and no keys outside required or optional.
func compressionKeys(payload *jsonx.Object, required []string, optional ...string) error {
	for _, key := range required {
		if _, held := payload.Get(key); !held {
			return fault.Refuse(fault.ReasonInvalidParams, key, "missing required key")
		}
	}
	for _, key := range payload.Keys() {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			return fault.Refuse(fault.ReasonInvalidParams, key, "unknown payload key")
		}
	}
	return nil
}

// compressionText extracts a non-empty UTF-8 identity string within authority.IdentityMax.
func compressionText(field string, value any) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", fault.Refuse(fault.ReasonInvalidParams, field, "value must be a string")
	}
	return text, authority.Identity(field, text)
}

// optionalText returns nil for null, *string for a string, or invalid_params otherwise.
func optionalText(field string, value any) (*string, error) {
	if value == nil {
		return nil, nil
	}
	text, ok := value.(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "value must be null or a string")
	}
	return &text, nil
}

// compressionNumber extracts a finite int64 or float64 from value.
func compressionNumber(value any) (float64, bool) {
	switch n := value.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return 0, false
}

// compressionCount extracts a non-negative int64 from value.
func compressionCount(value any) (int64, bool) {
	n, ok := value.(int64)
	return n, ok && n >= 0
}

// compressionLease validates a lease TTL in seconds within [0.1, 3600].
func compressionLease(field string, value any) (float64, error) {
	ttl, ok := compressionNumber(value)
	if !ok || ttl < leaseShortest || ttl > leaseLongest {
		return 0, fault.Refuse(fault.ReasonInvalidParams, field, "lease TTL must be between 0.1 and 3600 seconds")
	}
	return ttl, nil
}

// compressionWatermark extracts null or a non-negative int64 watermark.
func compressionWatermark(field string, value any) (*int64, error) {
	if value == nil {
		return nil, nil
	}
	id, ok := compressionCount(value)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "watermark must be null or a non-negative integer")
	}
	return &id, nil
}
