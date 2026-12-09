package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const columns = `s.id, s.profile, s.source, s.surface, s.owner, s.owner_since, s.created_by, s.relation, s.conversation_id, COALESCE(s.subagent_id, ''),
	COALESCE(s.transcript_path, ''), s.account, s.effort, s.speed, s.route_from, COALESCE(s.user_id, ''), COALESCE(s.session_key, ''),
	COALESCE(s.chat_id, ''), COALESCE(s.chat_type, ''), COALESCE(s.thread_id, ''), COALESCE(s.display_name, ''), COALESCE(s.origin_json, ''), COALESCE(s.model, ''),
	COALESCE(s.model_config, ''), COALESCE(s.parent_session_id, ''), s.started_at, s.ended_at, COALESCE(s.end_reason, ''), s.message_count,
	s.tool_call_count, s.api_call_count, s.input_tokens, s.output_tokens, s.cache_read_tokens, s.cache_write_tokens, s.reasoning_tokens,
	COALESCE(s.cwd, ''), COALESCE(s.git_branch, ''), COALESCE(s.git_repo_root, ''), COALESCE(s.billing_provider, ''), COALESCE(s.billing_base_url, ''),
	COALESCE(s.estimated_cost_usd, 0), COALESCE(s.actual_cost_usd, 0), COALESCE(s.cost_status, ''), COALESCE(s.cost_source, ''),
	COALESCE(s.pricing_version, ''), COALESCE(s.title, ''), COALESCE(s.title_source, ''), ` + rowRecency + `, COALESCE(s.last_activity_at, s.started_at),
	COALESCE(s.last_activity_description, ''), COALESCE(s.last_activity_provenance, ''), s.rewind_count, s.archived, s.auto_archived, s.pinned,
	s.hidden, s.yolo, s.last_read_at, s.runtime_revision, s.runtime_generation, s.fork_after_row_id, COALESCE(s.billing_mode, ''),
	COALESCE(s.project_id, ''), COALESCE(s.transport_profile, ''), ` + branchFirst + `, s.actual_cost_usd IS NOT NULL, COALESCE(s.project_id = '', 0)`

// branchFirst is the SQL expression, over the session row under the alias s, for the full text of the first message the user sent in the
// branch that opens the row's conversation, after the messages the branch copied from its source: of the rows that branchPrompt allows,
// the first by place whose place is past the highest id the branch copied, as the branch's own messages are stored after every row it
// copied whatever their times. A branch is its conversation's first session, so the row of the branch and the row of each continuation
// of it read the same message, and every other row reads an empty text (upstream portability.hydrate_branch_first_messages)
const branchFirst = `CASE WHEN s.relation IN ('` + sessions.RelationBranch + `', '` + sessions.RelationContinuation + `') THEN COALESCE((SELECT fm.content
	FROM sessions fb JOIN messages fm ON fm.session_id = fb.id WHERE fb.id = s.conversation_id AND fb.relation = '` + sessions.RelationBranch + `'
	AND COALESCE(fm.display_slot, fm.id) > fb.fork_after_row_id AND ` + branchPrompt + ` ORDER BY COALESCE(fm.display_slot, fm.id) LIMIT 1), '')
	ELSE '' END`

// branchPrompt is firstPrompt("fm") written out, since columns is a constant
const branchPrompt = `fm.role = 'user' AND fm.content IS NOT NULL AND COALESCE(fm.display_kind, '') <> 'hidden' AND fm.summary = 0 AND ` +
	`fm.model_only = 0 AND (fm.active = 1 OR fm.compacted = 1) AND NOT EXISTS (SELECT 1 FROM messages peer WHERE peer.session_id = ` +
	`fm.session_id AND peer.message_uid = fm.message_uid AND peer.model_only = 0 AND (peer.active = 1 OR peer.compacted = 1) AND ` +
	`(peer.active > fm.active OR (peer.active = fm.active AND peer.id > fm.id)))`

// rowRecency is lastActive("s") written out, since columns is a constant: the most recent trusted time of the session row, the newer of its
// activity and its newest message time, else its start, and NULL when none of them is a trusted time. The unread state reads it, as
// upstream's session_unread reads the last_active of _sql_session_last_active, so a reply stored after the read mark and before the next
// activity stamp reads as unread
const rowRecency = `COALESCE((SELECT MAX(act_v.v) FROM (SELECT s.last_activity_at AS v UNION ALL SELECT (SELECT MAX(act_m.timestamp) FROM messages
	act_m INDEXED BY idx_messages_session_time WHERE act_m.session_id = s.id AND act_m.timestamp ` + routeTimes + `)) act_v WHERE act_v.v ` +
	routeTimes + `), (SELECT win.v FROM (SELECT s.started_at AS v) win WHERE win.v ` + routeTimes + `))`

// firstPrompt returns the SQL condition for the rows under the alias that can open what the user sent in a session: the row the shown-row
// rule shows for its message, with text the user sent, neither hidden nor a summary
func firstPrompt(alias string) string {
	return alias + `.role = 'user' AND ` + alias + `.content IS NOT NULL AND COALESCE(` + alias + `.display_kind, '') <> 'hidden' AND ` + alias +
		`.summary = 0 AND ` + shownRow(alias)
}

// previewSQL returns an SQL expression for the full text of the first message that the user sent in the session row under the alias, or an
// empty string when there is no such message: of the rows that firstPrompt allows, the first by place, as the user is shown them.
func previewSQL(alias string) string {
	return `COALESCE((SELECT m.content FROM messages m WHERE m.session_id = ` + alias + `.id AND ` + firstPrompt("m") +
		` ORDER BY COALESCE(m.display_slot, m.id) LIMIT 1), '')`
}

type scanner interface {
	Scan(dest ...any) error
}

func scan(row scanner, extra ...any) (*sessionsv1.Session, error) {
	s := &sessionsv1.Session{Peer: &sessionsv1.Peer{}, Usage: &sessionsv1.Usage{}}
	var started, active float64
	var ended, read, since, recent sql.NullFloat64
	var owner, createdBy, branched string
	var archived, autoArchived, pinned, hidden, yolo int
	dest := []any{&s.Id, &s.Profile, &s.Source, &s.Surface, &owner, &since, &createdBy, &s.Relation, &s.ConversationId, &s.SubagentId, &s.TranscriptPath,
		&s.Account, &s.Effort, &s.Speed, &s.RouteFrom, &s.Peer.UserId, &s.Peer.SessionKey, &s.Peer.ChatId, &s.Peer.ChatType, &s.Peer.ThreadId,
		&s.Peer.DisplayName, &s.Peer.Origin, &s.Model, &s.ModelConfig, &s.ParentId, &started, &ended, &s.EndReason, &s.Messages, &s.ToolCalls, &s.Usage.ApiCalls, &s.Usage.Input, &s.Usage.Output,
		&s.Usage.CacheRead, &s.Usage.CacheWrite, &s.Usage.Reasoning, &s.Directory, &s.GitBranch, &s.GitRoot, &s.Provider, &s.BaseUrl,
		&s.Usage.EstimatedCost, &s.Usage.ActualCost, &s.Usage.CostStatus, &s.Usage.CostSource, &s.Usage.PricingVersion, &s.Title, &s.TitleSource, &recent,
		&active, &s.Activity, &s.LastActivityProvenance, &s.Rewinds, &archived, &autoArchived, &pinned, &hidden, &yolo, &read, &s.RuntimeRevision,
		&s.RuntimeGeneration, &s.ForkAfterRowId, &s.BillingMode, &s.ProjectId, &s.TransportProfile, &branched, &s.Usage.Billed, &s.ProjectDetached}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	// The first message of a branch reads as a preview does: on one line, a skill turn as the command typed, and a summary as nothing
	s.FirstBranchMessage = preview(branched)
	// A session that no stamp reached, and a stored source outside the vocabulary, read as the unknown provenance, so a reader only ever
	// meets the values that sessions.NormalizeProvenance gives
	s.LastActivityProvenance = sessions.NormalizeProvenance(s.LastActivityProvenance)
	// A stored instant reaches the record only inside the trust window of sessions.Trusted, so a time that a damaged or hand-edited row
	// holds never reaches a client as a date. An activity time outside the window reads as the start, and a start outside it as no time
	s.Created, s.Updated = trustedStamp(started), trustedStamp(active)
	if s.Updated == nil {
		s.Updated = trustedStamp(started)
	}
	if ended.Valid {
		s.Ended = trustedStamp(ended.Float64)
	}
	if read.Valid {
		s.Read = trustedStamp(read.Float64)
	}
	// The watermark reads as unread while the session's recency (rowRecency), or its start when no time of it is trusted, came after it:
	// the 0 of a mark unread lies before every activity, and NULL, never marked, reads as read (upstream session_unread)
	recency := started
	if recent.Valid {
		recency = recent.Float64
	}
	s.Unread = read.Valid && recency > read.Float64
	if owner != "" {
		s.Owner = &sessionsv1.Owner{Process: owner}
		if since.Valid && sessions.Trusted(since.Float64) {
			s.Owner.Since = trustedStamp(since.Float64)
		} else {
			s.Owner.Since = trustedStamp(started)
		}
	} else if createdBy != "" {
		s.Owner = &sessionsv1.Owner{Process: createdBy}
	}
	s.Archived, s.AutoArchived, s.Pinned, s.Hidden, s.Yolo = archived != 0, autoArchived != 0, pinned != 0, hidden != 0, yolo != 0
	return s, nil
}

// preview returns a listed session's first message on one line and in full: what the user typed first, or the command for a skill turn. It
// returns an empty string when the message is a summary. Lists show the preview in full where it fits and in the row detail where it does
// not.
func preview(raw string) string {
	if sessions.IsSummary(raw) {
		return ""
	}
	if described, ok := sessions.DescribeSkill(raw, " "); ok {
		raw = described
	}
	return strs.Line(raw)
}

func (s *store) Create(ctx context.Context, session *sessionsv1.Session, list ...*sessionsv1.Message) (*sessionsv1.Session, error) {
	// The start time and a minted id come from one clock reading, so the id carries the second the session started
	at := time.Now()
	if session.GetCreated() != nil {
		at = session.GetCreated().AsTime()
	}
	id := session.GetId()
	if id == "" {
		id = sessions.NewID(at, sessions.DefaultHex)
	}
	relation, parent := session.GetRelation(), session.GetParentId()
	switch {
	case parent != "" && relation == "":
		return nil, errors.New("A session made from another says how it came from it.")
	case relation == sessions.RelationContinuation:
		return nil, errors.New("Only a compression continues a session.")
	case relation != "" && !slices.Contains(sessions.Relations, relation):
		return nil, fmt.Errorf("%s is no way a session comes from another.", relation)
	case relation != "" && parent == "":
		return nil, errors.New("A session that came from another session needs that session's id.")
	}
	started := seconds(at)
	title, err := sessions.SanitizeTitle(session.GetTitle())
	if err != nil {
		return nil, err
	}
	peer := session.GetPeer()
	source, surface := surfaceName(session.GetSource()), surfaceName(session.GetSource())
	if strings.TrimSpace(session.GetSurface()) != "" {
		surface = surfaceName(session.GetSurface())
	}
	// freed is the session that gave its title up to the new one, which the watchers hear of too
	var freed string
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		freed = ""
		// The id is checked first in the write, so a racing create of the same id sees the row. A session with the id is a conflict, and
		// an id a delete retired is never made again: a plain create answers it as not found
		if err := createConflict(ctx, tx, id); err != nil {
			if retired, ok := errors.AsType[*fault.Retired](err); ok {
				return &fault.Retired{Session: retired.Session, Reason: fault.ReasonNotFound}
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, subagent_id, transcript_path,
			user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json, model, model_config, parent_session_id, started_at, cwd,
			git_branch, git_repo_root, billing_provider, billing_base_url, hidden, yolo, account)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''),
			NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)`,
			id, session.GetProfile(), source, surface, s.self(), relation, id, session.GetSubagentId(), session.GetTranscriptPath(),
			peer.GetUserId(), peer.GetSessionKey(), peer.GetChatId(), peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(), peer.GetOrigin(),
			session.GetModel(), session.GetModelConfig(), parent, started, session.GetDirectory(), session.GetGitBranch(), session.GetGitRoot(),
			session.GetProvider(), session.GetBaseUrl(), boolInt(session.GetHidden()), boolInt(session.GetYolo()), session.GetAccount()); err != nil {
			return err
		}
		// A session made from another takes the working folder and the git facts of its parent where it has none, and one that is no
		// subagent also the project of its parent, so it stays in the folder and project lists with its parent (upstream
		// _inherit_parent_session_metadata)
		if parent != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+inheritFrom("cwd", "git_repo_root", "git_branch")+` WHERE id = ?`, id); err != nil {
				return err
			}
			if relation != sessions.RelationSubagent {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+inheritFrom("project_id")+` WHERE id = ?`, id); err != nil {
					return err
				}
			}
		}
		for _, m := range list {
			if err := insert(ctx, tx, id, m); err != nil {
				return err
			}
		}
		if len(list) > 0 {
			if err := recount(ctx, tx, id); err != nil {
				return err
			}
		}
		if title == "" {
			return nil
		}
		// The session that holds the title gives it up when the title lands here, so the watchers hear of it too
		var err error
		freed, err = s.takeTitle(ctx, tx, id, title, cmp.Or(session.GetTitleSource(), sessions.TitleUser))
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
	return s.Get(ctx, id)
}

// surfaceName returns the stored name for a surface. Every session that icebath creates or takes up uses this rule: the name is trimmed
// and lowercased, and an empty name becomes tui, the terminal app surface.
func surfaceName(given string) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(given)), "tui")
}

// createdSurface returns the source a session takes from the label of a surface it runs on: the label as surfaceName stores it, and an
// empty string for a label that names no surface, empty, local or unknown, which then fills nothing
func createdSurface(label string) string {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "", "local", "unknown":
		return ""
	}
	return surfaceName(label)
}

// unsetSource is the SQL condition of a session source that no surface filled yet: empty, local or unknown, the labels a write stores
// before the surface that made the session is known
const unsetSource = `COALESCE(source, '') IN ('', 'local', 'unknown')`

// stampSource fills the source of the session with source in the caller's write while it is unset (unsetSource), then gives the source of
// the session to its compression ancestors (stampAncestors). An empty source fills nothing
func stampSource(ctx context.Context, tx *sql.Tx, id, source string) error {
	if source == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET source = ? WHERE id = ? AND `+unsetSource, source, id); err != nil {
		return err
	}
	return stampAncestors(ctx, tx, id)
}

// stampAncestors gives the source of the session to the compression ancestors that have none, in the caller's write, so a list that shows
// a summarized conversation by its first session matches it by the surface its continuation ran on. The walk climbs from the session to
// its parent while the parent ended for compression with the session as the continuation a walk of the chain takes (continuationStep), at
// most sessions.ChainLimit steps. A parent with the same source is walked through, and a parent with another source stops the walk. A
// session whose own source is unset stamps nothing
func stampAncestors(ctx context.Context, tx *sql.Tx, id string) error {
	var source string
	var parent sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(source, ''), parent_session_id FROM sessions WHERE id = ?`, id).Scan(&source, &parent)
	if errors.Is(err, sql.ErrNoRows) || err == nil && createdSurface(source) == "" {
		return nil
	}
	if err != nil {
		return err
	}
	// One read climbs the parents that ended for compression on the same source and finds whether any compression ancestor it reaches has
	// no source, and the walk is left out when none has (upstream _UNSET_ANCESTOR_SQL)
	var unset int
	err = tx.QueryRowContext(ctx, `WITH RECURSIVE up(pid, n) AS (SELECT parent_session_id, 1 FROM sessions WHERE id = ?1
		UNION ALL SELECT s.parent_session_id, up.n + 1 FROM up JOIN sessions s ON s.id = up.pid
		WHERE s.end_reason = 'compression' AND s.source = ?2 AND up.n < ?3)
		SELECT 1 FROM up JOIN sessions s ON s.id = up.pid WHERE s.end_reason = 'compression'
		AND LOWER(TRIM(COALESCE(s.source, ''))) IN ('', 'local', 'unknown') LIMIT 1`, id, source, sessions.ChainLimit).Scan(&unset)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	current := id
	for range sessions.ChainLimit {
		if !parent.Valid || parent.String == "" {
			return nil
		}
		var above string
		var next sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT COALESCE(source, ''), parent_session_id FROM sessions WHERE id = ?`, parent.String).Scan(&above, &next)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case createdSurface(above) != "" && above != source:
			return nil
		}
		var step string
		err = tx.QueryRowContext(ctx, continuationStep, parent.String).Scan(&step)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case step != current:
			return nil
		}
		if above != source {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET source = ? WHERE id = ?`, source, parent.String); err != nil {
				return err
			}
		}
		current, parent = parent.String, next
	}
	return nil
}

// sessionFill is what the constructor upsert of a session row that exists fills, each value only where the row has none
type sessionFill struct {
	// source is the source the session takes from the surface it was made on (createdSurface), empty to fill none
	source string
	// model and prompt fill an unset model and system prompt, empty for none
	model, prompt string
	// config holds constructor settings, nil for none
	config map[string]any
	// parented is set when the upsert named the parent of the session
	parented bool
}

// inheritFrom returns the assignments that fill each of the columns of a session row from its parent row while the column is unset
func inheritFrom(columns ...string) string {
	sets := make([]string, len(columns))
	for i, column := range columns {
		sets[i] = column + ` = COALESCE(` + column + `, (SELECT p.` + column + ` FROM sessions p WHERE p.id = sessions.parent_session_id))`
	}
	return strings.Join(sets, ", ")
}

// fillSession runs the constructor upsert on a session row that exists, in the caller's write: the receipt operation session.create runs
// it after its own checks. The model fills an unset model, the prompt an unset system prompt, kept once by its hash, and the source an
// unset source. Constructor settings land when the row has no settings, a nil value removing its key, and beside the reset marker when
// that marker is all the row has. A subagent row a child.reserve made holds the marker of the session it was delegated from
// (reserveDelegateKey), and the settings merge beside it as a JSON merge patch, an object merging into the stored object and a null
// removing its key. Any other stored settings stay. When the upsert named the parent, the row takes the working folder and the git facts of
// its parent where it has none, and a continuation of a summary also the chat facts and the transport profile of its parent, so a
// continuation published before the chat facts were known stays routable. The source of the session then reaches its compression
// ancestors (stampAncestors). A session the store does not have is sessions.ErrNotFound
func fillSession(ctx context.Context, tx *sql.Tx, id string, fill sessionFill) error {
	var settings sql.NullString
	var prompted bool
	err := tx.QueryRowContext(ctx, `SELECT model_config, system_prompt_hash IS NOT NULL FROM sessions WHERE id = ?`, id).
		Scan(&settings, &prompted)
	if errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model = COALESCE(model, NULLIF(?1, '')),
		source = CASE WHEN ?2 <> '' AND `+unsetSource+` THEN ?2 ELSE source END WHERE id = ?3`, fill.model, fill.source, id); err != nil {
		return err
	}
	if fill.prompt != "" && !prompted {
		if err := storePrompt(ctx, tx, id, fill.prompt, nil); err != nil {
			return err
		}
	}
	if len(fill.config) > 0 {
		held := settingsOf(settings)
		_, reset := held[resetMarker]
		_, delegated := held[reserveDelegateKey]
		switch {
		case delegated:
			patch, err := authority.StoredObject(fill.config)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET model_config = json_patch(model_config, ?) WHERE id = ? AND json_valid(model_config)`,
				patch, id); err != nil {
				return err
			}
		case len(held) == 0, reset && len(held) == 1:
			if err := mergeConfig(ctx, tx, id, fill.config); err != nil {
				return err
			}
		}
	}
	if fill.parented {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+inheritFrom("cwd", "git_repo_root", "git_branch")+
			` WHERE id = ? AND parent_session_id IS NOT NULL`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+inheritFrom("user_id", "session_key", "chat_id", "chat_type", "thread_id",
			"display_name", "origin_json", "transport_profile")+` WHERE id = ? AND relation = ? AND EXISTS (SELECT 1 FROM sessions p
			WHERE p.id = sessions.parent_session_id AND p.end_reason = ?)`, id, sessions.RelationContinuation, sessions.EndCompression); err != nil {
			return err
		}
	}
	return stampAncestors(ctx, tx, id)
}

func (s *store) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
	// The record is an exact read of the usage totals: the deltas queued before it are written first, waiting at most
	// sessions.UsageFlushWait, after which the read gives the committed totals
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	session, err := get(ctx, db, id)
	done()
	if err != nil {
		return nil, err
	}
	s.owners(session)
	return session, nil
}

func (s *store) Sessions(ctx context.Context, ids []string) ([]*sessionsv1.Session, error) {
	ids = slices.Compact(slices.Sorted(slices.Values(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" }))))
	if len(ids) == 0 {
		return nil, nil
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	var out []*sessionsv1.Session
	for _, chunk := range chunks(ids) {
		rows, err := db.QueryContext(ctx, `SELECT `+columns+`, `+previewSQL("s")+` FROM sessions s WHERE s.id IN (`+marks(len(chunk))+`)`,
			strings2any(chunk)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var raw string
			session, err := scan(rows, &raw)
			if err != nil {
				rows.Close()
				return nil, err
			}
			session.Preview = preview(raw)
			out = append(out, session)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	s.owners(out...)
	return out, nil
}

func get(ctx context.Context, q querier, id string) (*sessionsv1.Session, error) {
	session, err := scan(q.QueryRowContext(ctx, `SELECT `+columns+` FROM sessions s WHERE s.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, sessions.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	session.Helpers, err = helpers(ctx, q, id)
	return session, err
}

// helpers returns the usage totals for each helper task in the session and leaves out the main loop rows. It returns nil when no helper
// ran.
func helpers(ctx context.Context, q querier, id string) (map[string]*sessionsv1.Usage, error) {
	rows, err := q.QueryContext(ctx, `SELECT task, SUM(api_call_count), SUM(input_tokens), SUM(output_tokens), SUM(cache_read_tokens),
		SUM(cache_write_tokens), SUM(reasoning_tokens), SUM(estimated_cost_usd), SUM(actual_cost_usd) FROM session_model_usage
		WHERE session_id = ? AND task != '' GROUP BY task`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[string]*sessionsv1.Usage
	for rows.Next() {
		var task string
		usage := &sessionsv1.Usage{}
		if err := rows.Scan(&task, &usage.ApiCalls, &usage.Input, &usage.Output, &usage.CacheRead, &usage.CacheWrite, &usage.Reasoning,
			&usage.EstimatedCost, &usage.ActualCost); err != nil {
			return nil, err
		}
		if out == nil {
			out = map[string]*sessionsv1.Usage{}
		}
		out[task] = usage
	}
	return out, rows.Err()
}

func (s *store) Resolve(ctx context.Context, profile, ref string) (*sessionsv1.Session, error) {
	if ref = strings.TrimSpace(ref); ref == "" {
		return nil, sessions.ErrNotFound
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	session, err := resolve(ctx, db, profile, ref)
	done()
	if err != nil {
		return nil, err
	}
	s.owners(session)
	return session, nil
}

// resolve returns the session in the profile that the ref identifies. The ref is the session id, a unique start of an id, otherwise the
// session title.
func resolve(ctx context.Context, db querier, profile, ref string) (*sessionsv1.Session, error) {
	// When a profile is given, ids match only that profile's sessions, so an id start only needs to be unique among them
	scope, args := "", []any{ref, escapeLike(ref) + "%"}
	if profile != "" {
		scope, args = " AND profile = ?", append(args, profile)
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM sessions WHERE (id = ? OR id LIKE ? ESCAPE '\')`+scope+
		` ORDER BY (id = ?) DESC, started_at DESC LIMIT 2`, append(args, ref)...)
	if err != nil {
		return nil, err
	}
	ids, err := collect(rows)
	if err != nil {
		return nil, err
	}
	if len(ids) > 0 && (ids[0] == ref || len(ids) == 1) {
		return get(ctx, db, ids[0])
	}
	if len(ids) > 1 {
		return nil, sessions.ErrNotFound
	}
	return titled(ctx, db, profile, ref)
}

// lineage returns every session that shares a conversation with one of the given sessions, in start order.
func lineage(ctx context.Context, q querier, ids ...string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var out []string
	for _, chunk := range chunks(ids) {
		rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE conversation_id IN (SELECT conversation_id FROM sessions WHERE id IN (`+
			marks(len(chunk))+`)) ORDER BY started_at, id`, strings2any(chunk)...)
		if err != nil {
			return nil, err
		}
		found, err := collect(rows)
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			if !slices.Contains(out, id) {
				out = append(out, id)
			}
		}
	}
	return out, nil
}

// family returns every session that shares a conversation with one of the given sessions, plus every session in each subagent conversation
// below them, at every depth.
func family(ctx context.Context, q querier, ids []string) ([]string, error) {
	out, err := lineage(ctx, q, ids...)
	if err != nil {
		return nil, err
	}
	frontier := out
	for len(frontier) > 0 {
		var next []string
		for _, chunk := range chunks(frontier) {
			rows, err := q.QueryContext(ctx, `SELECT id FROM sessions WHERE relation = ? AND parent_session_id IN (`+marks(len(chunk))+`)`,
				append([]any{sessions.RelationSubagent}, strings2any(chunk)...)...)
			if err != nil {
				return nil, err
			}
			children, err := collect(rows)
			if err != nil {
				return nil, err
			}
			members, err := lineage(ctx, q, children...)
			if err != nil {
				return nil, err
			}
			for _, id := range members {
				if !slices.Contains(out, id) {
					out = append(out, id)
					next = append(next, id)
				}
			}
		}
		frontier = next
	}
	return out, nil
}

// recount counts the active messages and tool calls in the session again and writes the counts into the session record.
func recount(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET
		message_count = (SELECT COUNT(*) FROM messages WHERE session_id = ?1 AND active = 1),
		tool_call_count = COALESCE((SELECT SUM(json_array_length(tool_calls)) FROM messages WHERE session_id = ?1 AND active = 1 AND json_valid(tool_calls)), 0)
		WHERE id = ?1`, id)
	return err
}
