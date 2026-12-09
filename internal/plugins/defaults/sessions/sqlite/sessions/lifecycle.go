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

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// endSQL stamps the end of a session with the time and the reason while the session has not ended, so the first end it gets stays
const endSQL = `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`

// retireQueuedSQL takes the active user rows of a session that sessions.QueuedPromptKey still marks out of the model's view. The rows stay
// stored, as rewound rows, and a row taken out already is not matched again
const retireQueuedSQL = `UPDATE messages SET active = 0 WHERE session_id = ? AND role = 'user' AND active = 1
	AND COALESCE(json_extract(CASE WHEN json_valid(display_metadata) THEN display_metadata ELSE '{}' END, '$.` + sessions.QueuedPromptKey + `'), 0) = 1`

// discardBlockers finds what makes a session one in use, which DiscardUnadmitted leaves to Delete: an input the ledger admitted to it, a
// worker execution on it, a local receipt that the session holds, that routes to it or that lists it as a segment, a continuation or a
// subagent session made from it, and its own place as a continuation, which the session that compression ended before it needs
const discardBlockers = `SELECT 1 FROM admissions WHERE session_id = ?1
	UNION ALL SELECT 1 FROM worker_executions WHERE session_id = ?1
	UNION ALL SELECT 1 FROM session_receipts WHERE session_id = ?1 OR target_id = ?1
	UNION ALL SELECT 1 FROM session_receipt_segments WHERE segment_id = ?1
	UNION ALL SELECT 1 FROM sessions WHERE parent_session_id = ?1 AND relation IN ('` + sessions.RelationContinuation + `', '` +
	sessions.RelationSubagent + `')
	UNION ALL SELECT 1 FROM sessions WHERE id = ?1 AND relation = '` + sessions.RelationContinuation + `'
	LIMIT 1`

func (s *store) End(ctx context.Context, id, reason string) error {
	if !sessions.Boundary(reason) && reason != sessions.EndImported {
		return fault.Refuse(fault.ReasonInvalidParams, "reason", "the reason does not end a conversation")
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
		return false, fault.Refuse(fault.ReasonInvalidParams, "reason", "the reason is no boundary that a reset ends a session with")
	}
	if id == "" {
		return false, nil
	}
	var ended bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		ended = false
		if err := s.check(ctx, tx, id, false); err != nil {
			// A session the store does not have is not ended, and nothing is written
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
		// A prompt that waited behind a turn before the session was left never ran, and a turn after the return must not take it up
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
		// The user is back, so the archive the idle sweep put on the conversation comes off, while an archive a person chose stays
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
			// A session the store does not have holds no rows to take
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

// retireQueuedRows runs retireQueuedSQL for the session inside the caller's write, and returns how many rows it took out of the model's
// view. When it took any, the message and tool call counts of the session are counted again over the rows left active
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

// unarchiveResumed takes the archive of the idle sweep off the conversation of the session inside the caller's write, through
// unarchiveSwept, and returns the sessions it un-archived, in start order. A conversation with no archived session, and one a person
// archived in any of its sessions, gives none. Each session it un-archives must not be run by another live process, as for Mark, and a
// refusal rolls the whole write back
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
			// An open session has no end to clear, a summary's end belongs to its chain and a boundary ends the conversation for good
			return nil
		}
		// A continuation carries the conversation on, so the session it continues stays closed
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
		// The end is cleared only while it is still exactly the end read above, so a close that lands meanwhile stays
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
		Msg("Cleared the end a session kept while the process that routes to it showed it still runs, so it can be summarized and a later close is saved")
	s.changed(id)
	return cleared, true, nil
}

func (s *store) CreateExclusive(ctx context.Context, session *sessionsv1.Session, prompt string) (*sessionsv1.Session, error) {
	title, err := sessions.SanitizeTitle(session.GetTitle())
	if err != nil {
		return nil, err
	}
	// The model settings are a JSON object, and an empty object stores no settings
	var config any
	if raw := strings.TrimSpace(session.GetModelConfig()); raw != "" {
		var given map[string]any
		if err := json.Unmarshal([]byte(raw), &given); err != nil || given == nil {
			return nil, fault.Refuse(fault.ReasonInvalidParams, "model_config", "the model settings given for the session are not a JSON object")
		}
		if len(given) > 0 {
			config = raw
		}
	}
	// The start time and a minted id come from one clock reading, so the id carries the second the session started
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
		// The id is checked before the title, so an id that a session has is refused as taken whatever its title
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
			// A session that holds the title gives it up only where a rename could take it, and the watchers hear of that session too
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
		// Neither path removes a session another live process runs, nor one a turn or a summary runs in
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		if err := s.requireUnleased(ctx, tx, id); err != nil {
			return err
		}
		var one int
		switch err := tx.QueryRowContext(ctx, discardBlockers, id).Scan(&one); {
		case err == nil:
			// A session in use goes through Delete, which retires its ids, and live work on it refuses here as it refuses the delete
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
		// A branch, a fork or a spawned session made from it stays without a parent, and the rest goes with the session row through the
		// cascades of the schema. No retirement marker is written, so the id can be created again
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
	// This process may have run the removed session, so the registry tells every OnOwning listener to check its sessions again
	s.registry.Owning()
	s.deleted(ctx, map[string][]string{profile: {id}}, "delete", id)
	return []string{id}, nil
}

// emptyChatRule picks the sessions of the profile, or of every profile for an empty one, that ended with no message, neither counted nor
// stored, and are neither archived nor in a pinned conversation. A session with stored rows that a rewind or a compaction left out of its
// count is not empty, and the sessions made from a removed session stay without a parent (upstream _EMPTY_SESSION_WHERE, _EMPTY_SWEEP_WHERE)
func emptyChatRule(profile string) emptyRule {
	return emptyRule{where: `s.message_count = 0 AND s.ended_at IS NOT NULL AND s.archived = 0 AND ` + unpinnedSQL("s") + `
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id) AND (? = '' OR s.profile = ?)`, args: []any{profile, profile}}
}

// deleteEmpty is the maintenance task delete_empty: it deletes the sessions of the request's profile, or of every profile for an empty one,
// that emptyChatRule picks, as the prune sweeps a session, and on a dry run counts them and deletes nothing. A session that another live
// process runs or made, that a turn lease or a summary lock holds, or that has live work stays (upstream count_empty_sessions,
// delete_empty_sessions)
func (s *store) deleteEmpty(ctx context.Context, r *sessionsv1.MaintainRequest, progress sessions.Progress) error {
	found, stopped, err := s.sweepRows(ctx, emptyChatRule(r.GetProfile()), r.GetDryRun())
	if err != nil {
		return err
	}
	if len(found) == 0 {
		return &sessions.Unneeded{Text: "No session ended with no message outside the archive and the pinned conversations, so none needs deleting."}
	}
	what := strs.Count(len(found), "session") + " that ended with no message"
	switch {
	case r.GetDryRun():
		progress("The task would delete "+what+". Run it without a dry run to delete them.", sessions.ToneGood)
	case stopped:
		progress("Deleted "+what+", and stopped there because another writer kept the database busy. Run the task again for the rest.",
			sessions.ToneWarn)
	default:
		progress("Deleted "+what+".", sessions.ToneGood)
	}
	return nil
}

func (s *store) Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error) {
	var child, freed string
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		freed = ""
		// The clone's id and its start time come from one clock reading, so the id carries the second the clone started
		at := time.Now()
		child = sessions.NewID(at, sessions.DefaultHex)
		// A clone of the whole conversation, cut at no message, is made from its newest session, which holds all of it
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
		// The clone is a new session that belongs to whoever makes it, with the request surface as its source and surface, and with the
		// source messages, model settings and prompt, the tools the prompt was built with, the billing route and the project. It keeps nothing
		// that says who has the source: not its chat, its hand-over, its client shell, its owner or its marks. It also drops the goal, which
		// stays with the session that set it. The clone is on none of the source accounts, so it counts on no account until it runs and picks
		// its own account.
		made := surfaceName(branch.GetSource())
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, model, model_config,
			system_prompt_hash, tool_names, tools_hash, parent_session_id, started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url,
			billing_mode, project_id, effort, speed, yolo)
			SELECT ?, profile, ?, ?, ?, ?, ?, model, CASE WHEN json_valid(model_config) THEN json_remove(model_config, '$.`+goalKey+`',
			'$.`+sessions.SeatsKey+`', '$.`+sessions.ClientKey+`') ELSE NULL END, system_prompt_hash, tool_names, tools_hash, id, ?, cwd, git_branch,
			git_repo_root, billing_provider, billing_base_url, billing_mode, project_id, effort, speed, yolo FROM sessions WHERE id = ?`, child, made, made,
			s.self(), sessions.RelationBranch, child, seconds(at), parent.GetId()); err != nil {
			return err
		}
		// The clone takes the rows the user is shown before the place of the message it is cut at, so a copy goes with its message and a
		// pruned message takes its shortened row and its archived body together. It also takes the rows the model reads before the message's live row,
		// so a summary, whose place is after every message it stands for, stays in the clone's model context. A message the source does not
		// hold cuts both at its id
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
		// Every column is copied but the id, the session, the slot and the chat app's message id, since the clone is on no chat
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
		// The clone's rows take their slots from the clone's own ids: every row but the first of its uid gets the id of that first row
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET display_slot = (SELECT MIN(prior.id) FROM messages prior
			WHERE prior.session_id = messages.session_id AND prior.message_uid = messages.message_uid)
			WHERE session_id = ? AND id > (SELECT MIN(prior.id) FROM messages prior WHERE prior.session_id = messages.session_id
			AND prior.message_uid = messages.message_uid)`, child); err != nil {
			return err
		}
		if err := recount(ctx, tx, child); err != nil {
			return err
		}
		// The clone's own messages start after the highest id it copied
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

// takeTitle sets the title of the session inside the caller's write as setTitle does, and returns the session that gave the title up for
// it, which the watchers then hear of too, or an empty string when no session held the title or nothing was stored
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
