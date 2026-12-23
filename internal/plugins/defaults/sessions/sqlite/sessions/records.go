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

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	s.hidden, s.approval_mode, s.last_read_at, s.runtime_revision, s.runtime_generation, s.fork_after_row_id, COALESCE(s.billing_mode, ''),
	COALESCE(s.project_id, ''), COALESCE(s.transport_profile, ''), ` + branchFirst + `, s.actual_cost_usd IS NOT NULL, COALESCE(s.project_id = '', 0)`

// branchFirst selects the full text of the first user message sent in the opening branch of the row's
// conversation (after any messages copied at fork time). Non-branch conversations return an empty string.
const branchFirst = `CASE WHEN s.relation IN ('` + sessions.RelationBranch + `', '` + sessions.RelationContinuation + `') THEN COALESCE((SELECT fm.content
	FROM sessions fb JOIN messages fm ON fm.session_id = fb.id WHERE fb.id = s.conversation_id AND fb.relation = '` + sessions.RelationBranch + `'
	AND COALESCE(fm.display_slot, fm.id) > fb.fork_after_row_id AND ` + branchPrompt + ` ORDER BY COALESCE(fm.display_slot, fm.id) LIMIT 1), '')
	ELSE '' END`

// branchPrompt expands firstPrompt("fm") because SQLite column lists must be constants.
const branchPrompt = `fm.role = 'user' AND fm.content IS NOT NULL AND COALESCE(fm.display_kind, '') <> 'hidden' AND fm.summary = 0 AND ` +
	`fm.model_only = 0 AND (fm.active = 1 OR fm.compacted = 1) AND NOT EXISTS (SELECT 1 FROM messages peer WHERE peer.session_id = ` +
	`fm.session_id AND peer.message_uid = fm.message_uid AND peer.model_only = 0 AND (peer.active = 1 OR peer.compacted = 1) AND ` +
	`(peer.active > fm.active OR (peer.active = fm.active AND peer.id > fm.id)))`

// rowRecency expands lastActive("s") for constant column projections: newest trusted timestamp across
// activity, messages, or start time.
const rowRecency = `COALESCE((SELECT MAX(act_v.v) FROM (SELECT s.last_activity_at AS v UNION ALL SELECT (SELECT MAX(act_m.timestamp) FROM messages
	act_m INDEXED BY idx_messages_session_time WHERE act_m.session_id = s.id AND act_m.timestamp ` + routeTimes + `)) act_v WHERE act_v.v ` +
	routeTimes + `), (SELECT win.v FROM (SELECT s.started_at AS v) win WHERE win.v ` + routeTimes + `))`

// firstPrompt returns the SQL predicate matching visible non-hidden user messages eligible for preview or branch openings.
func firstPrompt(alias string) string {
	return alias + `.role = 'user' AND ` + alias + `.content IS NOT NULL AND COALESCE(` + alias + `.display_kind, '') <> 'hidden' AND ` + alias +
		`.summary = 0 AND ` + shownRow(alias)
}

// previewSQL returns the full text of the first visible user message in the aliased session, or empty if absent.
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
	var archived, autoArchived, pinned, hidden int
	dest := []any{&s.Id, &s.Profile, &s.Source, &s.Surface, &owner, &since, &createdBy, &s.Relation, &s.ConversationId, &s.SubagentId, &s.TranscriptPath,
		&s.Account, &s.Effort, &s.Speed, &s.RouteFrom, &s.Peer.UserId, &s.Peer.SessionKey, &s.Peer.ChatId, &s.Peer.ChatType, &s.Peer.ThreadId,
		&s.Peer.DisplayName, &s.Peer.Origin, &s.Model, &s.ModelConfig, &s.ParentId, &started, &ended, &s.EndReason, &s.Messages, &s.ToolCalls, &s.Usage.ApiCalls, &s.Usage.Input, &s.Usage.Output,
		&s.Usage.CacheRead, &s.Usage.CacheWrite, &s.Usage.Reasoning, &s.Directory, &s.GitBranch, &s.GitRoot, &s.Provider, &s.BaseUrl,
		&s.Usage.EstimatedCost, &s.Usage.ActualCost, &s.Usage.CostStatus, &s.Usage.CostSource, &s.Usage.PricingVersion, &s.Title, &s.TitleSource, &recent,
		&active, &s.Activity, &s.LastActivityProvenance, &s.Rewinds, &archived, &autoArchived, &pinned, &hidden, &s.ApprovalMode, &read, &s.RuntimeRevision,
		&s.RuntimeGeneration, &s.ForkAfterRowId, &s.BillingMode, &s.ProjectId, &s.TransportProfile, &branched, &s.Usage.Billed, &s.ProjectDetached}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	// Normalize branch opening preview text like regular session previews.
	s.FirstBranchMessage = preview(branched)
	// Map unknown or missing provenance values to normalized defaults.
	s.LastActivityProvenance = sessions.NormalizeProvenance(s.LastActivityProvenance)
	// Clamp out-of-range persisted timestamps, falling back Updated to Created when Updated is untrusted.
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
	// Mark unread when trusted recency exceeds the last_read_at watermark (NULL means read; 0 precedes any timestamp).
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
	s.Archived, s.AutoArchived, s.Pinned, s.Hidden = archived != 0, autoArchived != 0, pinned != 0, hidden != 0
	return s, nil
}

// preview formats a session's first user message as a single line, resolving skill commands and hiding summaries.
func preview(raw string) string {
	if sessions.IsSummary(raw) {
		return ""
	}
	if described, ok := sessions.DescribeSkill(raw, " "); ok {
		raw = described
	}
	return strs.Line(raw)
}

// approvalMode validates a session approval mode (manual, smart, off, or empty to inherit the profile mode).
func approvalMode(mode string) error {
	switch mode {
	case "", approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off:
		return nil
	}
	return fmt.Errorf("Invalid approval mode %q: expected manual, smart, off, or empty.", mode)
}

func (s *store) Create(ctx context.Context, session *sessionsv1.Session, list ...*sessionsv1.Message) (*sessionsv1.Session, error) {
	// Derive both started_at and generated session IDs from the same timestamp.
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
		return nil, errors.New("child session with parent_id requires relation")
	case relation == sessions.RelationContinuation:
		return nil, errors.New("only compression can create a continuation session")
	case relation != "" && !slices.Contains(sessions.Relations, relation):
		return nil, fmt.Errorf("unsupported session relation %q", relation)
	case relation != "" && parent == "":
		return nil, errors.New("child session with relation requires parent_id")
	}
	if err := approvalMode(session.GetApprovalMode()); err != nil {
		return nil, err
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
	// Tracking any session with a transferred unique title so watchers are notified.
	var freed string
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		freed = ""
		// Check ID conflicts first, mapping retired deletion markers to not_found on plain Create calls.
		if err := createConflict(ctx, tx, id); err != nil {
			if retired, ok := errors.AsType[*fault.Retired](err); ok {
				return &fault.Retired{Session: retired.Session, Reason: fault.ReasonNotFound}
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, subagent_id, transcript_path,
			user_id, session_key, chat_id, chat_type, thread_id, display_name, origin_json, model, model_config, parent_session_id, started_at, cwd,
			git_branch, git_repo_root, billing_provider, billing_base_url, hidden, approval_mode, account)
			VALUES (?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''),
			NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?)`,
			id, session.GetProfile(), source, surface, s.self(), relation, id, session.GetSubagentId(), session.GetTranscriptPath(),
			peer.GetUserId(), peer.GetSessionKey(), peer.GetChatId(), peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(), peer.GetOrigin(),
			session.GetModel(), session.GetModelConfig(), parent, started, session.GetDirectory(), session.GetGitBranch(), session.GetGitRoot(),
			session.GetProvider(), session.GetBaseUrl(), boolInt(session.GetHidden()), session.GetApprovalMode(),
			session.GetAccount()); err != nil {
			return err
		}
		// Inherit empty directory, git metadata, and (except for subagents) project_id from parent_session_id.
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
		// Steal duplicate active title if present so both sessions notify watchers.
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

// surfaceName normalizes a surface name to trimmed lowercase, surface.Unstated for an empty one.
func surfaceName(given string) string {
	return cmp.Or(surfaces.Normalize(given), surfaces.Unstated)
}

// createdSurface normalizes non-placeholder surface labels, returning empty for blank, "local", or "unknown".
func createdSurface(label string) string {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "", "local", "unknown":
		return ""
	}
	return surfaceName(label)
}

// unsetSource matches placeholder source values written before a surface label is known.
const unsetSource = `COALESCE(source, '') IN ('', 'local', 'unknown')`

// stampSource backfills an unset session source and propagates it up compression ancestors.
func stampSource(ctx context.Context, tx *sql.Tx, id, source string) error {
	if source == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET source = ? WHERE id = ? AND `+unsetSource, source, id); err != nil {
		return err
	}
	return stampAncestors(ctx, tx, id)
}

// stampAncestors propagates id's concrete source up through unset compression ancestors (up to sessions.ChainLimit hops),
// stopping when a parent has a different concrete source or is not continued via continuationStep.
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
	// Pre-checking whether any compression ancestor has an empty or generic source before walking hop by hop.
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

// sessionFill specifies default fields to populate on an existing session row only when currently unset.
type sessionFill struct {
	source        string
	model, prompt string
	config        map[string]any
	parented      bool
}

// inheritFrom builds SQL SET clauses copying unset columns from the session's parent_session_id row.
func inheritFrom(columns ...string) string {
	sets := make([]string, len(columns))
	for i, column := range columns {
		sets[i] = column + ` = COALESCE(` + column + `, (SELECT p.` + column + ` FROM sessions p WHERE p.id = sessions.parent_session_id))`
	}
	return strings.Join(sets, ", ")
}

// fillSession updates an existing session row inside tx for session.create: fills unset model, deduplicated system prompt
// by hash, source, and model_config (initializing empty or reset-only rows, merging JSON patch updates alongside any
// reserveDelegateKey marker on child.reserve rows, and dropping keys mapped to nil). When parent_session_id is provided,
// inherits missing directory/git fields and, for compression continuations, peer/chat routing fields, then updates ancestor timestamps.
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
	// Flush the session's own pending usage deltas before reading so its usage totals are current.
	s.flushUsageOf(ctx, id, sessions.UsageFlushWait)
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

// helpers returns summed usage totals grouped by non-empty task name, or nil when empty.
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

// resolve looks up a session by exact ID, unique ID prefix within profile, or title.
func resolve(ctx context.Context, db querier, profile, ref string) (*sessionsv1.Session, error) {
	// Scope prefix matching to profile when specified.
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

// lineage returns all sessions sharing a conversation_id with any of ids, ordered by started_at and id.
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

// family returns all sessions in ids' conversations plus all descendant subagent conversations recursively.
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

// recount recomputes active message_count and tool_call_count and stores them on the session row.
func recount(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET
		message_count = (SELECT COUNT(*) FROM messages WHERE session_id = ?1 AND active = 1),
		tool_call_count = COALESCE((SELECT SUM(json_array_length(tool_calls)) FROM messages WHERE session_id = ?1 AND active = 1 AND json_valid(tool_calls)), 0)
		WHERE id = ?1`, id)
	return err
}
