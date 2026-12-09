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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// The operations below are the compression family of the receipt stream: the summary lock, the failure cooldown and the counters, the
// watermark, the orphan reopen, the conversation boundary, the cleanup of a summary lock and of a turn lease, the three receipted reads,
// and the three writes that carry rows. Each runs inside the receipt transaction of receipt (receipts.go) on the session the write
// addresses, after the fences and the replay, so a payload check refuses only once the fences passed. Each reads and writes through the
// transaction it is given and never commits, and each refusal rolls the attempt back and leaves the sequence free. The reads run on the
// same transaction, so a read answers what the write that records it sees

// compressionOps returns the operations of the compression family, keyed by the names of workers.CompressionOperations,
// workers.ReadOperations and workers.CompactionOperations, and by workers.OpTurnCleanup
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

// leaseLongest and leaseShortest bound the lease time in seconds that a lock or lease request of the stream may ask for
const (
	leaseShortest = 0.1
	leaseLongest  = 3600.0
)

// workerLock returns the operation compression.lock.acquire, or compression.lock.renew with renew. The payload holds holder, identity
// text, and may hold ttl_seconds, a number from 0.1 to 3600 that is workers.LeaseTTL when left out. An acquire takes the summary lock of
// the session for the holder until now plus the ttl: a lock that expired before now, or whose holder names a process that has ended, is
// deleted first, and a live lock of the same holder keeps its expiry. A renew moves the expiry of the lock the holder has to now plus the
// ttl, expired or not. Both answer {"value": <whether the holder has the lock after the write>}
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

// workerLockHolder is the operation compression.lock.holder: it takes an empty payload and answers {"value": <the holder of the summary
// lock of the session that has not expired, null for none>}. Its receipt replays the holder recorded then
func workerLockHolder(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	var holder string
	err := tx.QueryRowContext(ctx, `SELECT holder FROM compression_locks WHERE session_id = ? AND expires_at > ?`, session, now()).Scan(&holder)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return map[string]any{"value": nil}, nil
	case err != nil:
		return nil, err
	}
	return map[string]any{"value": holder}, nil
}

// workerLockCleanup is the operation compression.cleanup: the payload is {"target", "holder"}, both identity text. The target must be a
// session the execution may read (compressionReadable) and must share the turn lease key of the session, else permission_denied, and the
// summary lock that holder has on the target is deleted. It answers {"value": null}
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

// workerTurnCleanup is the operation turn.cleanup: the payload is {"target", "holder"}, checked as compression.cleanup checks it, and the
// turn lease that holder has on the conversation of the session is deleted. It answers {"released": true}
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

// cleanupRequest checks the payload of a cleanup, {"target", "holder"}, and returns the target and the holder. Both are identity text,
// else invalid_params. A target outside what the execution may read, and a target whose turn lease key is not the key of the session,
// refuse as permission_denied, so a cleanup reaches no lock and no lease of another conversation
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
		return "", "", fault.Refuse(fault.ReasonPermissionDenied, "target", "the target belongs to another conversation")
	}
	return target, holder, nil
}

// workerCooldownRecord is the operation compression.cooldown.record: the payload is {"cooldown_until", "error"}, a finite number and text
// or null. The stored deadline becomes the later of the stored one and the one sent, a missing one taking the one sent, and the
// diagnostic is always replaced. It answers {"value": null}
func workerCooldownRecord(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"cooldown_until", "error"}); err != nil {
		return nil, err
	}
	deadline := payload.Value("cooldown_until")
	if _, ok := compressionNumber(deadline); !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "cooldown_until", "the cooldown deadline is not a finite number")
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

// workerCooldownRestore is the operation compression.cooldown.restore: the payload is {"snapshot": {"session_exists", "cooldown_until",
// "error"}}, with a bool, a finite number or null, and text or null. A snapshot captured without the session row refuses with
// workers.CooldownAbsentText. The deadline and the diagnostic are written as captured and read back, and a read back that differs refuses
// with workers.CooldownMismatchText, so the attempt writes nothing. It answers {"value": null}
func workerCooldownRestore(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, []string{"snapshot"}); err != nil {
		return nil, err
	}
	snapshot, ok := payload.Value("snapshot").(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "snapshot", "the snapshot is not a JSON object")
	}
	if err := compressionKeys(snapshot, []string{"session_exists", "cooldown_until", "error"}); err != nil {
		return nil, err
	}
	exists, ok := snapshot.Value("session_exists").(bool)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "session_exists", "whether the session existed is not a bool")
	}
	if !exists {
		return nil, fault.CooldownRestoreRefused(session, workers.CooldownAbsentText)
	}
	return restoreCooldown(ctx, tx, session, snapshot.Value("cooldown_until"), snapshot.Value("error"))
}

// workerCooldownClear is the operation compression.cooldown.clear: it takes an empty payload and runs the restore of a snapshot with the
// session row and no deadline or diagnostic
func workerCooldownClear(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	return restoreCooldown(ctx, tx, session, nil, nil)
}

// restoreCooldown writes the deadline and the diagnostic of a cooldown snapshot onto the session and reads them back. A deadline that is
// neither null nor a finite number, and a diagnostic that is neither null nor text, refuse as invalid_params. A read back that differs
// from what was written, or a session that is gone, refuses with fault.CooldownRestoreRefused
func restoreCooldown(ctx context.Context, tx *sql.Tx, session string, deadline, failure any) (any, error) {
	if deadline != nil {
		if _, ok := compressionNumber(deadline); !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "cooldown_until", "the cooldown deadline is not a finite number")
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

// sameNumber reports whether the stored float is exactly the number sent, so an int the float can't hold exactly reads as another value
func sameNumber(sent any, stored float64) bool {
	switch n := sent.(type) {
	case int64:
		return float64(n) == stored && stored >= math.MinInt64 && stored < math.MaxInt64 && int64(stored) == n
	case float64:
		return n == stored
	}
	return false
}

// workerCounter returns the operation that sets the compression counter in the column from the payload {"value"}. A count is an int of at
// least 0; the recovery deadline, with deadline, is a finite number or null, where null disarms it. Anything else refuses as
// invalid_params. It answers {"value": null}
func workerCounter(column string, deadline bool) operation {
	return func(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
		if err := compressionKeys(payload, []string{"value"}); err != nil {
			return nil, err
		}
		value := payload.Value("value")
		if deadline {
			if _, ok := compressionNumber(value); value != nil && !ok {
				return nil, fault.Refuse(fault.ReasonInvalidParams, "value", "the recovery deadline is neither null nor a finite number")
			}
		} else if _, ok := compressionCount(value); !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "value", "the count is not a whole number of at least 0")
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+column+` = ? WHERE id = ?`, value, session); err != nil {
			return nil, err
		}
		return map[string]any{"value": nil}, nil
	}
}

// workerWatermark is the operation compression.watermark: it takes an empty payload and answers {"value": <the newest active message id
// of the session, 0 for none>}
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

// workerReopen is the operation compression.reopen: it takes an empty payload and reopens the session when a summary ended it, no
// continuation came from it and no live summary lock is on it, deleting on the way a lock that expired or whose holder process is gone, as
// the store's own ReopenOrphan does. It answers {"value": <whether it reopened the session>}
func (s *store) workerReopen(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	if err := compressionKeys(payload, nil); err != nil {
		return nil, err
	}
	// A lock whose holder is a process that is gone is reclaimed, as the store's own ReopenOrphan reclaims it (endedLockHolder)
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

// workerBoundary is the operation compression.boundary: the payload is {"session_key", "source"}, which must be the session's own routing
// key and surface label, else permission_denied. A null key is the unset key, as an empty one is, so a session without a routing key
// matches either. It answers {"value": <the conversation generation of that chat, null when it never crossed a boundary>}. The chat is
// keyed the way an end that crosses a boundary counts it (bumpConversation)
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
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "session_key", "the chat is not the chat of the session")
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

// workerLineageContext is the operation compression.context: the payload is {"target"}, a session the execution may read. It answers
// workers.SessionContext: the whole record of the target as the store reads it, beside the stored system prompt, the stored tool list and
// the summary state the session keeps as stored (compressionState), so a summarizer reads its failure cooldown, its counters and its
// recovery deadline through its own receipts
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

// compressionState reads the summary state the session keeps beside its record, each column as stored: the failure cooldown deadline and
// its diagnostic, nil for none, the fallback, ineffective and overload counts, and the recovery deadline, nil when the clock is not armed
// and any finite number otherwise, a negative one included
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

// workerLineage is the operation compression.lineage: the payload is {"target"}, a session the execution may read. It answers
// workers.LineageView: the sessions the execution may read, then the compression lineage, the root, the tip, the resume target, the
// declared scope identity and the tool rotation root of the target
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

// workerHistory is the operation compression.history: the payload is the target, a session the execution may read, and the five switches
// of workers.HistoryRead, each a bool, else invalid_params. It answers workers.History with the conversation historyRows reads
func workerHistory(ctx context.Context, tx *sql.Tx, session string, payload *jsonx.Object) (any, error) {
	switches := []string{"include_ancestors", "include_inactive", "repair_alternation", "include_row_ids", "include_compacted"}
	if err := compressionKeys(payload, append([]string{"target"}, switches...)); err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, key := range switches {
		on, ok := payload.Value(key).(bool)
		if !ok {
			return nil, fault.Refuse(fault.ReasonInvalidParams, key, "the switch is not a bool")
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

// readTarget returns the target of a read payload once compressionReadable allowed it
func readTarget(ctx context.Context, q querier, session string, payload *jsonx.Object) (string, error) {
	target, err := compressionText("target", payload.Value("target"))
	if err != nil {
		return "", err
	}
	return target, compressionReadable(ctx, q, session, target)
}

// compressionReadable refuses a target the execution on the session may not read as permission_denied. It may read its session's
// lineage from the root to its tip (ancestryOf) and its session's compression chain, so the ancestors it was made from stay readable
// while sibling branches and other trees do not
func compressionReadable(ctx context.Context, q querier, session, target string) error {
	readable, err := readableFrom(ctx, q, session)
	if err != nil {
		return err
	}
	if !slices.Contains(readable, target) {
		return fault.Refuse(fault.ReasonPermissionDenied, "target", "the target is outside the lineage of the session")
	}
	return nil
}

// readableFrom lists what an execution on the session may read: its lineage from the root to the session, then its compression chain
// from the session to the tip, so the session itself appears twice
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

// ancestryOf returns the parent chain of the session, root first and the session last, climbing every relation for at most
// sessions.ChainLimit sessions and never coming back to a session it passed. A session the store does not have, and an empty id, give
// the id alone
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

// resumeFrom returns the session a resume of the session loads: the tip of its compression chain, then the deepest session below the tip
// over continuations that holds a message of any visibility, taking the latest started continuation at each step whatever the end of the
// session above it, for at most sessions.ChainLimit steps. It returns the tip when no session on that walk holds a message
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

// toolSurface is the surface label of a session a tool run made
const toolSurface = "tool"

// toolRotationRoot returns the root of the compression chain of a tool run: it climbs from the session while the session and its parent
// are both on the tool surface and the session continues a parent that a summary ended, for at most sessions.ChainLimit steps. A tool
// session made from a session on another surface, any other session, and a session the store does not have keep their own id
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

// declaredScope returns the declared scope identity of the session from one read of its row: whether it is a fork of its parent
// (sessions.Forked) and its surface label trimmed. A session the store does not have is no fork and has no label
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

// historyRows reads the conversation the history read asks for. The sessions are the target alone, or with Ancestors its resume lineage
// (resumeLineage, lineage.go): the sessions the target continues, oldest first, and the target last, never a continuation that came after
// the target. With Compacted and without Inactive the read is the view the user sees, without Compacted it is the active rows the model
// reads, or with Inactive every row, and each of those three is the replay read of the owner's Conversation for the same sessions
// (replayRows, resume.go), run on the receipt transaction, so the history of a worker and the conversation the owner reads can't drift
// apart. With Compacted and Inactive it is one row for each message among every row, removed rows included (generationRows). Each user and
// assistant message of every read reads with the text a load reads (loadedView). Without RowIDs each message then loses its row id, and
// with Repair the role order is mended (alternated) before the answer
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

// generationRows reads every row of the sessions, in the order the user sees them, as one row for each message (foldGenerations): a row
// a summary folded away and a removed row stay candidates, and the row shown for a message is its active row, then its newest. Each user and
// assistant message reads with the text a load reads (loadedView), and a bare tool marker as the text of an assistant message with tool
// calls reads as no text (unmarked), as in every replay read
func generationRows(ctx context.Context, q querier, ids []string) ([]*sessionsv1.Message, error) {
	listed, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// The ids are selected on the session index first and the rows fetched by id, so the rows of several sessions come in id order
	// without a sort that would copy every row into a temporary b-tree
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

// latestCopies scans rows that select session_id and then messageColumns, in id order. With fold, a message whose uid a later session of
// ids holds too, which a continuation copied from its parent, reads only as the copies of the latest session that holds it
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

// prefixed scans a row whose first column goes to first and whose other columns go where the scanner asks
type prefixed struct {
	rows  *sql.Rows
	first any
}

func (p prefixed) Scan(dest ...any) error {
	return p.rows.Scan(append([]any{p.first}, dest...)...)
}

// foldGenerations folds the rows of every visibility into one row for each message uid, at the lowest slot of any row of the uid, for a
// read of every row in the view the user sees. Rows only the model reads are left out, a removed row stays a candidate, and the row shown
// for a uid is the active one, then the newest (outshows)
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

// Finish reasons of an assistant message that a later assistant message replaces whole when the two run together
var supersededFinishes = []string{"verification_required", "verify_hook_continue"}

// alternated mends the role order of messages read from the store the way a resume mends them before the model reads them, in four
// passes: assistant messages that follow each other are merged, tool results that answer no call of the assistant message before them
// are dropped, tool calls that the tool results right after them do not answer are pruned, and plain user messages that follow each other
// are merged. A message a pass takes out leaves its row on the message that stands for it (keepAbsorbed), so a compaction that holds the
// mended list still names every stored row it covers. A message whose stored body a pass changed loses its version
func alternated(messages []*sessionsv1.Message) []*sessionsv1.Message {
	messages = mergeAssistants(messages)
	messages = dropStrayResults(messages)
	messages = pruneUnanswered(messages)
	return mergeUsers(messages)
}

// mergeAssistants merges each assistant message into the assistant message right before it: its calls join the calls before them, its
// text joins the text before it on a new line, and its reasoning fills reasoning that was empty. An assistant message whose finish asks
// for verification is replaced whole by the next one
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

// joinAssistant folds the assistant message m into prev and reports whether the text of m lives on in prev. Text with media is never
// joined, and an empty prev takes the body of m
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

// dropStrayResults drops each tool result that answers no call of the assistant message before it in its run. A user message ends a run
// and an assistant message starts one, and one call is answered once by whichever spelling of its id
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

// pruneUnanswered prunes from each assistant message the calls that the tool results right after it do not answer. A message left with
// no call and nothing else to say is dropped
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

// sayable reports whether the message carries something a provider reads besides its tool calls
func sayable(m *sessionsv1.Message) bool {
	return strings.TrimSpace(m.GetText()) != "" || m.GetReasoning() != "" || len(m.GetMedia()) > 0 || len(m.GetCarriers()) > 0 ||
		len(m.GetAttachments()) > 0
}

// mergeUsers merges each plain user message into the plain user message right before it, the two texts joined by a blank line. A summary
// carrier, a steer row, a message with media or attachments, and a message heard in passing next to one addressed to the agent are never
// merged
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

// steerDisplay is the display kind of a user row that steered a running turn
const steerDisplay = "steer"

// retireDropped puts the message a pass drops on the message kept before it, or keeps it in leading for the first message kept
func retireDropped(out, leading []*sessionsv1.Message, dropped *sessionsv1.Message) ([]*sessionsv1.Message, []*sessionsv1.Message) {
	if len(out) == 0 {
		return out, append(leading, dropped)
	}
	countRetired(out[len(out)-1], dropped)
	keepAbsorbed(out[len(out)-1], dropped, false)
	return out, leading
}

// retireLeading puts the messages a pass dropped before any message it kept on the first message kept, whose row follows theirs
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

// standsForRows reports whether the message stands for stored rows: it carries the version of its row, or counts rows it took over
func standsForRows(m *sessionsv1.Message) bool {
	return m.GetVersion() != "" || m.GetUnnamed() > 0
}

// retiredRow returns the fields a compaction matches the stored row of the message by
func retiredRow(m *sessionsv1.Message, own bool) *sessionsv1.Retired {
	var ids []string
	for _, call := range m.GetToolCalls() {
		ids = append(ids, call.GetId())
	}
	return &sessionsv1.Retired{Role: m.GetRole(), Text: m.GetText(), CallId: m.GetToolCallId(), CallIds: ids, Own: own}
}

// countRetired counts the stored row of the message that leaves the list on the survivor, when nothing else names that row: both are
// stored and the retired message has no row id. Its fields are recorded first, unless it records its own row already
func countRetired(survivor, retired *sessionsv1.Message) {
	if !standsForRows(survivor) || !standsForRows(retired) || retired.GetId() != 0 {
		return
	}
	survivor.Unnamed++
	if !slices.ContainsFunc(retired.GetRetired(), (*sessionsv1.Retired).GetOwn) {
		survivor.Retired = append(survivor.Retired, retiredRow(retired, false))
	}
}

// keepOwnRow records the fields of the stored row of the survivor before a merge rewrites its text, once, when it has no row id
func keepOwnRow(survivor *sessionsv1.Message) {
	if survivor.GetVersion() != "" && survivor.GetId() == 0 && !slices.ContainsFunc(survivor.GetRetired(), (*sessionsv1.Retired).GetOwn) {
		survivor.Retired = append(survivor.Retired, retiredRow(survivor, true))
	}
}

// keepAbsorbed moves onto the survivor the stored rows that the dropped message stood for: its row id, the row ids it absorbed, the rows it
// counted and their records. With folded the text of the dropped message lives on in the survivor, which then records its uid and the
// uids it absorbed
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

// workerArchive is the operation compression.archive: the in-place compaction of the session (compactTx) inside the receipt. The payload
// has messages, model_config_patch, watermark, lock_holder and tail_count, and may have carried_messages, covered_ids, unresolved_held and
// held_for_cas. Messages are rows of the session (compressionRows); a patch is null or an object whose keys are in workers.Sidecars; the
// watermark is null or an int of at least 0, null folding every active row; a lock holder is null or identity text; the tail is an int of
// at least 0; a carried list that is empty or absent is no list; covered ids are null or ints above 0; and the held lists are null or
// lists of messages. A lock holder that no longer holds an unexpired summary lock refuses with fault.CompressionInProgress, then a held
// row that another writer rewrote since it was read refuses with fault.HeldRowRewritten, both before any row moves. It answers
// workers.ArchiveResult with the active row count after the compaction and the row state of each message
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
			return nil, fault.Refuse(fault.ReasonInvalidParams, "covered_ids", "the covered ids are not a list")
		}
		covered = make([]int64, 0, len(list))
		for _, item := range list {
			id, ok := item.(int64)
			if !ok || id <= 0 {
				return nil, fault.Refuse(fault.ReasonInvalidParams, "covered_ids", "a covered id is not a whole number above 0")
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
		return nil, fault.Refuse(fault.ReasonInvalidParams, "tail_count", "the tail count is not a whole number of at least 0")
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

// lineageMarkers are the model settings keys that record where a session came from. A continuation takes those of its parent, and a
// publication that names one with another value is refused
var lineageMarkers = []string{"_branched_from", "_delegate_from", "_reset_from"}

// workerPublish is the operation compression.publish: the publication of the compression continuation of the session (continueTx)
// inside the receipt, which moves the execution onto the continuation. The payload has the fourteen keys of workers.Publication. The child
// id and the lock holder are identity text, the watermarks null or ints of at least 0, the lease true and the refresh a bool, the lease
// time a number from 0.1 to 3600, the messages rows of the session (compressionRows), the model and the system prompt null or text and the
// model settings null or an object, else invalid_params. A source, folder or profile that is not the parent's, a lineage marker unlike the
// parent's and a child id a session has are permission_denied, a child id a delete retired is the *fault.Retired of the deletion fence,
// and a session without a registered or running execution is stale_generation. In the same write the continuation gets the turn
// generation of the execution, the execution moves onto it, and each started or unknown input of that turn whose lineage ends at the
// parent has the continuation added to its lineage. It answers workers.PublishResult with the move and the row state of each message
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
		return nil, fault.Refuse(fault.ReasonInvalidParams, "require_compression_lease", "a publication checks the summary lock and names "+
			"whether it renews it")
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
				return nil, fault.Refuse(fault.ReasonPermissionDenied, facet.key, "the value is not the parent's")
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
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "the model settings are not a JSON object")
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
			return nil, fault.Refuse(fault.ReasonPermissionDenied, "model_config", "the lineage marker "+key+" is not the parent's")
		}
		if value, held := prior.Get(key); held {
			config[key] = value
		}
	}
	var taken int
	switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, child).Scan(&taken); {
	case err == nil:
		return nil, fault.Refuse(fault.ReasonPermissionDenied, "child_session_id", "a session has the child id")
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
		return nil, fault.Refuse(fault.ReasonStaleGeneration, "execution_id", "the session has no execution that takes writes")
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
	// The key an input is retried and queued by stays, and only the sessions its turn ran through follow the continuation
	if _, err := tx.ExecContext(ctx, `UPDATE admissions SET lineage_json = json_insert(lineage_json, '$[#]', ?) WHERE json_valid(lineage_json)
		AND json_extract(lineage_json, '$[#-1]') = ? AND generation = ? AND owner_epoch = ? AND status IN ('started', 'unknown')`, child, session,
		generation, epoch); err != nil {
		return nil, err
	}
	return workers.PublishResult{Parent: session, Session: child, Annotations: workers.Annotations(messages)}, nil
}

// workerCompressionAppend is the operation compression.append: the payload is {"messages", "compression_lock_holder",
// "turn_lease_holder", "turn_lease_ttl_seconds"}, with rows of the session (compressionRows), two holders that are null or identity text
// and a lease time from 0.1 to 3600. The rows go through appendTx, the append body of every transcript append, with the guards of a
// worker's append: the summary lock fences nothing, since it keeps two summaries apart and not a summary and an append; a turn lease
// holder must hold the turn lease of the conversation, else fault.TurnLeaseLost, and a lease of the holder that expired is renewed for
// the lease time; a session a summary ended refuses with a *fault.CompressionClosed naming its tip and is never reopened here; a message
// that names a stored row of the session is that row and is not stored again: it repairs or adopts that row (mendRow). The append writes
// no activity stamp and leaves an end for another reason as it is, as upstream worker_compression_append does. It answers
// workers.AppendResult with the count stored and the row state of each message, carrying the part of a row the append lent (lendRows)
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

// compressionRows reads the rows of a compression write: a list of at most workers.MaxBatch objects, each the protojson object of a
// message with the proto field names and the user, assistant, system or tool role, else invalid_params. A message that carries the id key
// must name a row of the session with it, else permission_denied, so an id of 0 or null, which names no row, is refused like the id of a
// row of another session. Messages are judged in order, each wholly before the next
func compressionRows(ctx context.Context, q querier, session string, value any) ([]*sessionsv1.Message, error) {
	list, ok := value.([]any)
	if !ok || len(list) > workers.MaxBatch {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "messages", "the messages are not a list of at most 1000 rows")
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
			return nil, fault.Refuse(fault.ReasonInvalidParams, "messages", "a row has no user, assistant, system or tool role")
		}
		if _, named := item.(*jsonx.Object).Get("id"); named {
			var found int
			err := q.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE session_id = ? AND id = ?`, session, m.GetId()).Scan(&found)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, fault.Refuse(fault.ReasonPermissionDenied, "messages", "a row names a stored row of another session")
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// compressionHeld reads a list of held messages of a compaction, each the protojson object of a message, else invalid_params
func compressionHeld(field string, value any) ([]*sessionsv1.Message, error) {
	list, ok := value.([]any)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "the held messages are not a list")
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

// compressionMessage reads one message of a payload: an object that protojson reads as a message with the proto field names. A key the
// message model lacks, or a value of the wrong type, is invalid_params. A negative id, a negative merge or drop count and an absorbed id
// below 1 are invalid_params too
func compressionMessage(field string, value any) (*sessionsv1.Message, error) {
	object, ok := value.(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "a row is not a JSON object")
	}
	data, err := object.MarshalJSON()
	if err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "a row has no JSON form")
	}
	m := &sessionsv1.Message{}
	if err := protojson.Unmarshal(data, m); err != nil {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "a row is not a message")
	}
	// The marks of the repair of alternating messages are counts and the ids of stored rows, as the records of a compaction hold them
	if m.GetId() < 0 || m.GetMerged() < 0 || m.GetUnnamed() < 0 ||
		slices.ContainsFunc(m.GetAbsorbedIds(), func(id int64) bool { return id <= 0 }) {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "a row holds a negative id or count, or an absorbed id below 1")
	}
	return m, nil
}

// sidecarPatch reads the model settings patch of a compaction: null, or an object whose keys are all in workers.Sidecars, else
// invalid_params. A nil value in the patch removes its key
func sidecarPatch(value any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	object, ok := value.(*jsonx.Object)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config_patch", "the patch is not a JSON object")
	}
	patch := make(map[string]any, object.Len())
	for _, key := range object.Keys() {
		if !slices.Contains(workers.Sidecars, key) {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config_patch", "the patch names a setting a compaction does not keep")
		}
		patch[key] = object.Value(key)
	}
	return patch, nil
}

// compressionKeys refuses a payload as invalid_params when it lacks a required key or holds a key that is neither required nor optional
func compressionKeys(payload *jsonx.Object, required []string, optional ...string) error {
	for _, key := range required {
		if _, held := payload.Get(key); !held {
			return fault.Refuse(fault.ReasonInvalidParams, key, "the payload lacks this key")
		}
	}
	for _, key := range payload.Keys() {
		if !slices.Contains(required, key) && !slices.Contains(optional, key) {
			return fault.Refuse(fault.ReasonInvalidParams, key, "the operation takes no such key")
		}
	}
	return nil
}

// compressionText returns the value as identity text: a string that is not empty, is UTF-8 and has at most authority.IdentityMax
// characters, else invalid_params
func compressionText(field string, value any) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", fault.Refuse(fault.ReasonInvalidParams, field, "the value is not text")
	}
	return text, authority.Identity(field, text)
}

// optionalText returns nil for a null value and the text for a string, and refuses any other value as invalid_params
func optionalText(field string, value any) (*string, error) {
	if value == nil {
		return nil, nil
	}
	text, ok := value.(string)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "the value is neither null nor text")
	}
	return &text, nil
}

// compressionNumber returns the value as a number and whether it is a finite one: an int of the int64 range or a float. A bool, an int
// past the range and a value that is not finite are no number
func compressionNumber(value any) (float64, bool) {
	switch n := value.(type) {
	case int64:
		return float64(n), true
	case float64:
		return n, !math.IsNaN(n) && !math.IsInf(n, 0)
	}
	return 0, false
}

// compressionCount returns the value as a count: an int of at least 0, never a bool or a float
func compressionCount(value any) (int64, bool) {
	n, ok := value.(int64)
	return n, ok && n >= 0
}

// compressionLease returns the value as a lease time in seconds: a finite number from 0.1 to 3600, else invalid_params
func compressionLease(field string, value any) (float64, error) {
	ttl, ok := compressionNumber(value)
	if !ok || ttl < leaseShortest || ttl > leaseLongest {
		return 0, fault.Refuse(fault.ReasonInvalidParams, field, "the lease time is not a number from 0.1 to 3600 seconds")
	}
	return ttl, nil
}

// compressionWatermark returns nil for a null watermark and the id for an int of at least 0, and refuses any other value as invalid_params
func compressionWatermark(field string, value any) (*int64, error) {
	if value == nil {
		return nil, nil
	}
	id, ok := compressionCount(value)
	if !ok {
		return nil, fault.Refuse(fault.ReasonInvalidParams, field, "the watermark is neither null nor a whole number of at least 0")
	}
	return &id, nil
}
