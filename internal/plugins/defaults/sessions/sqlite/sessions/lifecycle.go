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

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// endSQL records the end timestamp and reason only if the session has not already ended.
const endSQL = `UPDATE sessions SET ended_at = ?, end_reason = ?, abandoned_by = '' WHERE id = ? AND ended_at IS NULL`

// retireQueuedSQL deactivates active user rows still marked with sessions.QueuedPromptKey, preserving them as rewound rows.
const retireQueuedSQL = `UPDATE messages SET active = 0 WHERE session_id = ? AND role = 'user' AND active = 1
	AND COALESCE(json_extract(CASE WHEN json_valid(display_metadata) THEN display_metadata ELSE '{}' END, '$.` + sessions.QueuedPromptKey + `'), 0) = 1`

// discardBlockers identifies any admission, execution, receipt, continuation, or subagent reference that requires fenced Delete instead
// of in-place DiscardUnadmitted.
const discardBlockers = `SELECT 1 FROM admissions WHERE session_id = ?1
	UNION ALL SELECT 1 FROM worker_executions WHERE session_id = ?1
	UNION ALL SELECT 1 FROM session_receipts WHERE session_id = ?1 OR target_id = ?1
	UNION ALL SELECT 1 FROM session_receipt_segments WHERE segment_id = ?1
	UNION ALL SELECT 1 FROM sessions WHERE parent_session_id = ?1 AND relation IN ('` + sessions.RelationContinuation + `', '` +
	sessions.RelationSubagent + `')
	UNION ALL SELECT 1 FROM sessions WHERE id = ?1 AND relation = '` + sessions.RelationContinuation + `'
	LIMIT 1`

func (s *store) End(ctx context.Context, id, reason string) error {
	if !sessions.Boundary(reason) && reason != sessions.EndImported && !sessions.IsLedger(reason) {
		return fault.Refuse(fault.ReasonInvalidParams, "reason", "The end reason is not a valid way to end a conversation.")
	}
	var ended bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		ended = false
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		var err error
		ended, err = endSession(ctx, tx, id, reason)
		return err
	})
	if err != nil {
		return err
	}
	if ended {
		s.changed(id)
	}
	return nil
}

func (s *store) Promote(ctx context.Context, id, reason string) (bool, error) {
	reason = cmp.Or(reason, sessions.EndReset)
	if !sessions.Boundary(reason) {
		return false, fault.Refuse(fault.ReasonInvalidParams, "reason", "invalid reset boundary reason")
	}
	if id == "" {
		return false, nil
	}
	var ended bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		ended = false
		if err := s.check(ctx, tx, id, false); err != nil {
			// Skip missing sessions without writing anything.
			if errors.Is(err, sessions.ErrNotFound) {
				return nil
			}
			return err
		}
		var err error
		ended, err = endSession(ctx, tx, id, reason)
		return err
	})
	if err != nil {
		return false, err
	}
	if ended {
		s.changed(id)
	}
	return ended, nil
}

func (s *store) Reopen(ctx context.Context, id string) error {
	var touched []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		touched = nil
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Deactivate undrained queued prompts so resuming does not replay stale pre-pause inputs.
		retired, err := retireQueuedRows(ctx, tx, id)
		if err != nil {
			return err
		}
		reopened, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, end_reason = NULL WHERE id = ? AND ended_at IS NOT NULL
			AND COALESCE(end_reason, '') <> ?`, id, sessions.EndCompression)
		if err != nil {
			return err
		}
		n, err := reopened.RowsAffected()
		if err != nil {
			return err
		}
		if retired > 0 || n > 0 {
			touched = append(touched, id)
		}
		// Clear any idle-sweep archive flag on resume while preserving manual user archives.
		unarchived, err := s.unarchiveResumed(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, member := range unarchived {
			if !slices.Contains(touched, member) {
				touched = append(touched, member)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(touched) > 0 {
		s.changed(touched...)
	}
	return nil
}

func (s *store) RetireQueued(ctx context.Context, id string) (int, error) {
	var retired int64
	err := s.write(ctx, func(tx *sql.Tx) error {
		retired = 0
		if err := s.check(ctx, tx, id, false); err != nil {
			if errors.Is(err, sessions.ErrNotFound) {
				return nil
			}
			return err
		}
		var err error
		retired, err = retireQueuedRows(ctx, tx, id)
		return err
	})
	if err != nil {
		return 0, err
	}
	if retired > 0 {
		s.changed(id)
	}
	return int(retired), nil
}

// retireQueuedRows runs retireQueuedSQL inside tx and updates session message counts if any rows were deactivated.
func retireQueuedRows(ctx context.Context, tx *sql.Tx, id string) (int64, error) {
	result, err := tx.ExecContext(ctx, retireQueuedSQL, id)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return 0, err
	}
	return n, recount(ctx, tx, id)
}

func (s *store) Unarchive(ctx context.Context, id string) (bool, error) {
	var unarchived []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		var err error
		unarchived, err = s.unarchiveResumed(ctx, tx, id)
		return err
	})
	if err != nil {
		return false, err
	}
	if len(unarchived) == 0 {
		return false, nil
	}
	s.changed(unarchived...)
	return true, nil
}

// unarchiveResumed clears idle-sweep archives across id's lineage via unarchiveSwept, returning unarchived session IDs in start order.
// Any user-archived session in the lineage aborts unarchiving. Live-ownership checks apply per session.
func (s *store) unarchiveResumed(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	scope, err := lineage(ctx, tx, id)
	if err != nil || len(scope) == 0 {
		return nil, err
	}
	var archived []string
	for _, chunk := range chunks(scope) {
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE archived <> 0 AND id IN (`+marks(len(chunk))+`) ORDER BY started_at, id`,
			strings2any(chunk)...)
		if err != nil {
			return nil, err
		}
		found, err := collect(rows)
		if err != nil {
			return nil, err
		}
		archived = append(archived, found...)
	}
	if len(archived) == 0 {
		return nil, nil
	}
	changed, err := unarchiveSwept(ctx, tx, id)
	if err != nil || !changed {
		return nil, err
	}
	for _, member := range archived {
		if err := s.check(ctx, tx, member, false); err != nil {
			return nil, err
		}
	}
	return archived, nil
}

func (s *store) ReopenClosed(ctx context.Context, id, provenance string, patience time.Duration) (string, bool, error) {
	if id == "" {
		return "", false, nil
	}
	var cleared string
	var reopened bool
	err := s.writeWithin(ctx, patience, func(tx *sql.Tx) error {
		cleared, reopened = "", false
		var ended sql.NullFloat64
		var reason sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT ended_at, end_reason FROM sessions WHERE id = ?`, id).Scan(&ended, &reason)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case !ended.Valid || reason.String == sessions.EndCompression || sessions.Boundary(reason.String):
			// Open sessions, compression closures, and conversation boundaries cannot be reopened here.
			return nil
		}
		// Compressed parent sessions remain closed once a continuation exists.
		var continued int
		switch err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE parent_session_id = ? AND relation = ? LIMIT 1`, id,
			sessions.RelationContinuation).Scan(&continued); {
		case err == nil:
			return nil
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Compare-and-swap on the observed ended_at and end_reason so a concurrent close wins.
		result, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, end_reason = NULL WHERE id = ? AND ended_at = ? AND end_reason IS ?`,
			id, ended.Float64, reason)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		cleared, reopened = reason.String, n == 1
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if !reopened {
		return "", false, nil
	}
	log.Warn().Str("session", id).Str("reason", cleared).Str("provenance", provenance).
		Msg("Cleared premature session close because routing process is still live")
	s.changed(id)
	return cleared, true, nil
}

func (s *store) CreateExclusive(ctx context.Context, session *sessionsv1.Session, prompt string) (*sessionsv1.Session, error) {
	title, err := sessions.SanitizeTitle(session.GetTitle())
	if err != nil {
		return nil, err
	}
	// Model config must be a JSON object. Empty objects are omitted.
	var config any
	if raw := strings.TrimSpace(session.GetModelConfig()); raw != "" {
		var given map[string]any
		if err := json.Unmarshal([]byte(raw), &given); err != nil || given == nil {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "model_config must be a JSON object")
		}
		if len(given) > 0 {
			config = raw
		}
	}
	// Derive started_at and default session ID from the same timestamp so the ID encodes the creation second.
	at := time.Now()
	id := session.GetId()
	if id == "" {
		id = sessions.NewID(at, sessions.DefaultHex)
	}
	source, surface := surfaceName(session.GetSource()), surfaceName(session.GetSource())
	if strings.TrimSpace(session.GetSurface()) != "" {
		surface = surfaceName(session.GetSurface())
	}
	var created *sessionsv1.Session
	var freed string
	err = s.write(ctx, func(tx *sql.Tx) error {
		created, freed = nil, ""
		// Check ID conflicts before title conflicts.
		if err := createConflict(ctx, tx, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, conversation_id, model, model_config,
			started_at) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)`, id, session.GetProfile(), source, surface, s.self(), id, session.GetModel(),
			config, seconds(at)); err != nil {
			return err
		}
		if prompt != "" {
			if err := storePrompt(ctx, tx, id, prompt, nil); err != nil {
				return err
			}
		}
		var err error
		if title != "" {
			// Take reclaimable titles (such as from ended sessions) and notify watchers about the prior holder.
			if freed, err = s.takeTitle(ctx, tx, id, title, sessions.TitleUser); err != nil {
				return err
			}
		}
		created, err = get(ctx, tx, id)
		return err
	})
	if err != nil {
		return nil, err
	}
	if freed != "" {
		s.changed(id, freed)
	} else {
		s.changed(id)
	}
	s.owners(created)
	return created, nil
}

func (s *store) DiscardUnadmitted(ctx context.Context, id string) ([]string, error) {
	if id == "" {
		return nil, nil
	}
	var profile string
	var orphans []string
	var discarded, inUse bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		profile, orphans, discarded, inUse = "", nil, false, false
		err := tx.QueryRowContext(ctx, `SELECT profile FROM sessions WHERE id = ?`, id).Scan(&profile)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		}
		// Reject sessions owned by another live process or under an active turn lease.
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		if err := s.requireUnleased(ctx, tx, id); err != nil {
			return err
		}
		var one int
		switch err := tx.QueryRowContext(ctx, discardBlockers, id).Scan(&one); {
		case err == nil:
			// Sessions already in use fall back to fenced Delete (retiring their IDs), failing immediately if live work is active.
			inUse = true
			return refuseLiveWork(ctx, tx, true, []string{id})
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE parent_session_id = ? ORDER BY id`, id)
		if err != nil {
			return err
		}
		if orphans, err = collect(rows); err != nil {
			return err
		}
		// Detach child branches/forks/spawned sessions and delete without writing a retirement marker so the ID remains reusable.
		for _, query := range []string{
			`UPDATE sessions SET parent_session_id = NULL, runtime_revision = runtime_revision + 1 WHERE parent_session_id = ?`,
			`DELETE FROM messages WHERE session_id = ?`,
			`DELETE FROM sessions WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, query, id); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, unusedPrompts); err != nil {
			return err
		}
		discarded = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	if inUse {
		removed, err := s.Delete(ctx, id)
		if errors.Is(err, sessions.ErrNotFound) {
			return nil, nil
		}
		return removed, err
	}
	if !discarded {
		return nil, nil
	}
	s.changed(append([]string{id}, orphans...)...)
	// Refresh registry ownership listeners in case this process owned the discarded session.
	s.registry.Owning()
	s.deleted(ctx, map[string][]string{profile: {id}}, "delete", id)
	return []string{id}, nil
}

// emptyChatRule selects non-archived, unpinned ended sessions with zero counted or stored messages for profile (or all profiles if empty)
// (upstream _EMPTY_SESSION_WHERE, _EMPTY_SWEEP_WHERE).
func emptyChatRule(profile string) emptyRule {
	return emptyRule{where: `s.message_count = 0 AND s.ended_at IS NOT NULL AND s.archived = 0 AND ` + unpinnedSQL("s") + `
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND (? = '' OR s.profile = ?)`, args: []any{profile, profile}}
}

// deleteEmpty runs the delete_empty maintenance task, counting or deleting sessions matched by emptyChatRule while skipping live or
// busy sessions (upstream count_empty_sessions, delete_empty_sessions).
func (s *store) deleteEmpty(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	found, stopped, err := s.sweepRows(ctx, emptyChatRule(r.GetProfile()), r.GetDryRun())
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return &sessions.Unneeded{Text: "No non-archived, unpinned empty ended sessions to delete."}
	}
	what := strs.Count(len(found), "empty ended session")
	switch {
	case r.GetDryRun():
		progress("Dry run: would delete "+what+". Run without dry-run to delete.", sessions.ToneGood)
	case stopped:
		progress("Deleted "+what+", stopping early due to database contention. Run again for remaining sessions.", sessions.ToneWarn)
	default:
		progress("Deleted "+what+".", sessions.ToneGood)
	}
	return nil
}

func (s *store) Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error) {
	var child, freed string
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		freed = ""
		// Derive branch ID and started_at from the same timestamp so the ID encodes the creation second.
		at := time.Now()
		child = sessions.NewID(at, sessions.DefaultHex)
		// When Before is omitted, branch from the latest continuation segment so the full conversation history is copied.
		from := branch.GetId()
		if branch.GetBefore() == 0 {
			err := tx.QueryRowContext(ctx, `SELECT c.id FROM sessions c WHERE c.conversation_id = (SELECT conversation_id FROM sessions WHERE id = ?)
				ORDER BY c.started_at DESC, c.id DESC LIMIT 1`, from).Scan(&from)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		parent, err := get(ctx, tx, from)
		if err != nil {
			return err
		}
		// Copy model configuration, prompt, tools, billing route, and project, stripping source ownership, goal, client, and seat metadata.
		made := surfaceName(branch.GetSource())
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, model, model_config,
			system_prompt_hash, tool_names, tools_hash, parent_session_id, started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url,
			billing_mode, project_id, effort, speed, approval_mode)
			SELECT ?, profile, ?, ?, ?, ?, ?, model, CASE WHEN json_valid(model_config) THEN json_remove(model_config, '$.`+goalKey+`',
			'$.`+sessions.SeatsKey+`', '$.`+sessions.ClientKey+`') ELSE NULL END, system_prompt_hash, tool_names, tools_hash, id, ?, cwd, git_branch,
			git_repo_root, billing_provider, billing_base_url, billing_mode, project_id, effort, speed, approval_mode FROM sessions WHERE id = ?`, child, made, made,
			s.self(), sessions.RelationBranch, child, seconds(at), parent.GetId()); err != nil {
			return err
		}
		// Copy visible rows before the cut message's display slot plus active model-context rows (such as compaction summaries) before its
		// live ID, falling back to cutting both at Before when the message is absent.
		place, live := int64(1<<62), int64(1<<62)
		if before := branch.GetBefore(); before != 0 {
			var first sql.NullInt64
			err := tx.QueryRowContext(ctx, `SELECT COALESCE(m.display_slot, m.id), (SELECT MIN(a.id) FROM messages a WHERE a.session_id = m.session_id
				AND a.message_uid = m.message_uid AND a.active = 1) FROM messages m WHERE m.id = ? AND m.session_id = ?`, before, parent.GetId()).
				Scan(&place, &first)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				place, live = before, before
			case err != nil:
				return err
			case first.Valid:
				live = first.Int64
			default:
				live = before
			}
		}
		// Copy all message columns except id, session_id, display_slot, and platform_message_id.
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name, effect_disposition, timestamp,
			token_count, finish_reason, reasoning, failed, payload, active, compacted, summary, api_content, display_kind, display_metadata, model_only,
			message_uid, absorbed_message_uids, tool_call_uids, tool_call_uid, platform_message_id, observed, admission, once_key)
			SELECT ?, role, content, tool_calls, tool_call_id, tool_name, effect_disposition, timestamp, token_count, finish_reason, reasoning, failed,
			payload, active, compacted, summary, api_content, display_kind, display_metadata, model_only, message_uid, absorbed_message_uids,
			tool_call_uids, tool_call_uid, NULL, observed, admission, once_key
			FROM messages WHERE session_id = ? AND (active = 1 OR compacted = 1) AND (COALESCE(display_slot, id) < ? OR (active = 1 AND id < ?))
			ORDER BY id`, child, parent.GetId(), place, live); err != nil {
			return err
		}
		// Remap display_slot values in the branch to the branch's first copied row ID per message_uid.
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET display_slot = (SELECT MIN(prior.id) FROM messages prior
			WHERE prior.session_id = messages.session_id AND prior.message_uid = messages.message_uid)
			WHERE session_id = ? AND id > (SELECT MIN(prior.id) FROM messages prior WHERE prior.session_id = messages.session_id
			AND prior.message_uid = messages.message_uid)`, child); err != nil {
			return err
		}
		if err := recount(ctx, tx, child); err != nil {
			return err
		}
		// Recording the boundary row ID allows fork-only reads to distinguish copied messages from newly added rows.
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET fork_after_row_id = COALESCE((SELECT MAX(id) FROM messages WHERE session_id = ?1), 0)
			WHERE id = ?1`, child); err != nil {
			return err
		}
		if title := strings.TrimSpace(branch.GetTitle()); title != "" {
			freed, err = s.takeTitle(ctx, tx, child, title, sessions.TitleUser)
			return err
		}
		next, err := nextTitle(ctx, tx, parent.GetProfile(), cmp.Or(parent.GetTitle(), "clone"))
		if err != nil {
			return err
		}
		freed, err = s.takeTitle(ctx, tx, child, next, sessions.TitleDerived)
		return err
	})
	if err != nil {
		return nil, err
	}
	if freed != "" {
		s.changed(child, freed)
	} else {
		s.changed(child)
	}
	return s.Get(ctx, child)
}

// takeTitle assigns title within tx and returns any prior holder session ID that yielded it, or "".
func (s *store) takeTitle(ctx context.Context, tx *sql.Tx, id, title, source string) (string, error) {
	clean, err := sessions.SanitizeTitle(title)
	if err != nil {
		return "", err
	}
	holder := ""
	if clean != "" {
		if holder, err = titleHolderOf(ctx, tx, id, clean); err != nil {
			return "", err
		}
	}
	stored, err := s.setTitle(ctx, tx, id, clean, source)
	if err != nil || stored == "" {
		return "", err
	}
	return holder, nil
}
