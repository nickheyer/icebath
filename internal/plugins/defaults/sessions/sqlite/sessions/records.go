package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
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
	COALESCE(s.pricing_version, ''), COALESCE(s.title, ''), COALESCE(s.title_source, ''), COALESCE(s.last_activity_at, s.started_at),
	COALESCE(s.last_activity_description, ''), s.rewind_count, s.archived, s.auto_archived, s.pinned, s.hidden, s.yolo, s.last_read_at`

// previewSQL returns the first message the user sent in the session the alias names, whole.
func previewSQL(alias string) string {
	return `COALESCE((SELECT m.content FROM messages m WHERE m.session_id = ` + alias + `.id AND m.role = 'user' AND m.content IS NOT NULL
		AND (m.active = 1 OR m.compacted = 1) AND COALESCE(m.display_kind, '') <> 'hidden' AND m.summary = 0 ORDER BY m.id LIMIT 1), '')`
}

// Value of a JSON key of the model settings of the session the alias names, NULL for a row without it
func configKey(alias, key string) string {
	return "json_extract(CASE WHEN json_valid(" + alias + ".model_config) THEN " + alias + ".model_config ELSE '{}' END, '$." + key + "')"
}

// Session a compression continued in a later one, which listings show as its newest continuation instead
func continuedSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM sessions c WHERE c.parent_session_id = ` + alias + `.id AND c.relation = '` + sessions.RelationContinuation + `')`
}

type scanner interface {
	Scan(dest ...any) error
}

func scan(row scanner, extra ...any) (*sessionsv1.Session, error) {
	s := &sessionsv1.Session{Peer: &sessionsv1.Peer{}, Usage: &sessionsv1.Usage{}}
	var started, active float64
	var ended, read, since sql.NullFloat64
	var owner, createdBy string
	var archived, autoArchived, pinned, hidden, yolo int
	dest := []any{&s.Id, &s.Profile, &s.Source, &s.Surface, &owner, &since, &createdBy, &s.Relation, &s.ConversationId, &s.SubagentId, &s.TranscriptPath,
		&s.Account, &s.Effort, &s.Speed, &s.RouteFrom, &s.Peer.UserId, &s.Peer.SessionKey, &s.Peer.ChatId, &s.Peer.ChatType, &s.Peer.ThreadId,
		&s.Peer.DisplayName, &s.Peer.Origin, &s.Model, &s.ModelConfig, &s.ParentId, &started, &ended, &s.EndReason, &s.Messages, &s.ToolCalls, &s.Usage.ApiCalls, &s.Usage.Input, &s.Usage.Output,
		&s.Usage.CacheRead, &s.Usage.CacheWrite, &s.Usage.Reasoning, &s.Directory, &s.GitBranch, &s.GitRoot, &s.Provider, &s.BaseUrl,
		&s.Usage.EstimatedCost, &s.Usage.ActualCost, &s.Usage.CostStatus, &s.Usage.CostSource, &s.Usage.PricingVersion, &s.Title, &s.TitleSource,
		&active, &s.Activity, &s.Rewinds, &archived, &autoArchived, &pinned, &hidden, &yolo, &read}
	if err := row.Scan(append(dest, extra...)...); err != nil {
		return nil, err
	}
	s.Created, s.Updated = timestamppb.New(fromSeconds(started)), timestamppb.New(fromSeconds(active))
	if ended.Valid {
		s.Ended = timestamppb.New(fromSeconds(ended.Float64))
	}
	if read.Valid {
		s.Read = timestamppb.New(fromSeconds(read.Float64))
	}
	if owner != "" {
		s.Owner = &sessionsv1.Owner{Process: owner}
		if since.Valid {
			s.Owner.Since = timestamppb.New(fromSeconds(since.Float64))
		} else {
			s.Owner.Since = timestamppb.New(fromSeconds(started))
		}
	} else if createdBy != "" {
		s.Owner = &sessionsv1.Owner{Process: createdBy}
	}
	s.Archived, s.AutoArchived, s.Pinned, s.Hidden, s.Yolo = archived != 0, autoArchived != 0, pinned != 0, hidden != 0, yolo != 0
	return s, nil
}

// preview returns a listed session's first message on one line and whole: what the user typed first, a skill turn as its command. Lists
// show it whole where it fits and in the row's detail where it does not.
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
	id := session.GetId()
	if id == "" {
		id = newID(time.Now())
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
	started := now()
	if session.GetCreated() != nil {
		started = seconds(session.GetCreated().AsTime())
	}
	title, err := sessions.SanitizeTitle(session.GetTitle())
	if err != nil {
		return nil, err
	}
	peer := session.GetPeer()
	source, surface := surfaceName(session.GetSource()), surfaceName(session.GetSource())
	if strings.TrimSpace(session.GetSurface()) != "" {
		surface = surfaceName(session.GetSurface())
	}
	err = s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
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
		_, err := s.setTitle(ctx, tx, id, title, cmp.Or(session.GetTitleSource(), sessions.TitleUser))
		return err
	})
	if err != nil {
		return nil, err
	}
	s.changed(id)
	return s.Get(ctx, id)
}

// Name a surface is kept under, the one rule for every session made or taken up: trimmed and lowercased, the app's for none
func surfaceName(given string) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(given)), "tui")
}

// Session id carrying when it was made: date, time and six random hex digits
func newID(at time.Time) string {
	return at.Format("20060102_150405") + "_" + strs.Random(3)
}

func (s *store) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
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

// What the calls of each helper task of the session took, the main loop's own rows left out. nil when no helper ran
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

// Session of the profile the ref names: its id, the unique start of one, otherwise its title
func resolve(ctx context.Context, db querier, profile, ref string) (*sessionsv1.Session, error) {
	// Ids name only the profile's sessions when a profile is given, so the start of one is unique among them alone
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

func (s *store) Titled(ctx context.Context, profile, title string) (*sessionsv1.Session, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	session, err := titled(ctx, db, profile, strings.TrimSpace(title))
	done()
	if err != nil {
		return nil, err
	}
	s.owners(session)
	return session, nil
}

// Session of the profile a title names, the latest numbered continuation of it first, save for a Bot Session, whose title is its own; any
// profile's when none is given
func titled(ctx context.Context, db querier, profile, title string) (*sessionsv1.Session, error) {
	if title == "" {
		return nil, sessions.ErrNotFound
	}
	scope, args := "", []any{}
	if profile != "" {
		scope, args = " AND profile = ?", []any{profile}
	}
	var id string
	err := db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE title = ?`+scope+` ORDER BY started_at DESC LIMIT 1`, append([]any{title}, args...)...).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if id == "" || title != sessions.BotChat {
		var numbered string
		err := db.QueryRowContext(ctx, `SELECT id FROM sessions WHERE title LIKE ? ESCAPE '\'`+scope+` ORDER BY started_at DESC LIMIT 1`,
			append([]any{escapeLike(title) + " #%"}, args...)...).Scan(&numbered)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if numbered != "" {
			id = numbered
		}
	}
	if id == "" {
		return nil, sessions.ErrNotFound
	}
	return get(ctx, db, id)
}

// Condition that a session's owner is a live process, with its arguments. One no session meets when none lives
func ownedSQL(alias string, keys []string) (string, []any) {
	if len(keys) == 0 {
		return "0", nil
	}
	// The owner <> '' term lets SQLite use the partial index idx_sessions_owner.
	return alias + ".owner <> '' AND " + alias + ".owner IN (" + marks(len(keys)) + ")", strings2any(keys)
}

// Conditions and arguments of a filter over the sessions alias s
func (s *store) where(f *sessionsv1.Filter, upkeep bool) ([]string, []any) {
	var where []string
	var args []any
	add := func(clause string, values ...any) {
		where = append(where, clause)
		args = append(args, values...)
	}
	if len(f.GetIds()) > 0 {
		add("s.id IN ("+marks(len(f.GetIds()))+")", strings2any(f.GetIds())...)
	}
	if !upkeep {
		if !f.GetIncludeArchived() && !f.GetOnlyArchived() {
			add("s.archived = 0")
		}
		if !f.GetIncludeHidden() {
			add("s.hidden = 0")
		}
		// Every session of a subagent's conversation was made by the subagent
		if !f.GetIncludeChildren() && !s.config.GetBool(sessionsconfig.ShowSubagents) {
			add("s.source <> 'subagent'")
		}
		if !f.GetIncludeEmpty() {
			add("(s.message_count > 0 OR s.title IS NOT NULL OR s.pinned = 1)")
		}
		if len(f.GetIds()) == 0 {
			add("NOT " + continuedSQL("s"))
		}
	}
	if f.GetOnlyOwned() {
		clause, values := ownedSQL("s", s.living())
		add(clause, values...)
	}
	if relations := f.GetRelations(); len(relations) > 0 {
		add("s.relation IN ("+marks(len(relations))+")", strings2any(relations)...)
	}
	if f.GetOnlyPinned() {
		add("s.pinned = 1")
	}
	if f.GetOnlyArchived() {
		add("s.archived = 1")
	}
	if f.GetSource() != "" {
		add("(s.source = ? OR s.surface = ?)", f.GetSource(), f.GetSource())
	}
	if len(f.GetExcludeSources()) > 0 {
		add("s.source NOT IN ("+marks(len(f.GetExcludeSources()))+")", strings2any(f.GetExcludeSources())...)
	}
	if f.GetProfile() != "" {
		add("s.profile = ?", f.GetProfile())
	}
	if dir := strings.TrimRight(f.GetDirectory(), `/\`); dir != "" {
		add(`(s.cwd = ? OR s.cwd LIKE ? ESCAPE '\')`, dir, escapeLike(dir)+"/%")
	}
	// The repository root, otherwise the folder, holding the words, which a last part that is them does too
	if workspace := strings.ToLower(strings.TrimSpace(f.GetWorkspace())); workspace != "" {
		add(`LOWER(COALESCE(NULLIF(s.git_repo_root, ''), s.cwd, '')) LIKE ? ESCAPE '\'`, "%"+escapeLike(workspace)+"%")
	}
	if words := f.GetSearch(); words != "" {
		needle := "%" + escapeLike(words) + "%"
		add(`(s.id LIKE ? ESCAPE '\' OR s.title LIKE ? ESCAPE '\' OR `+previewSQL("s")+` LIKE ? ESCAPE '\')`, needle, needle, needle)
	}
	last := "COALESCE(s.last_activity_at, s.started_at)"
	if t := f.GetActiveBefore(); t != nil {
		add(last+" < ?", seconds(t.AsTime()))
	}
	if t := f.GetActiveAfter(); t != nil {
		add(last+" >= ?", seconds(t.AsTime()))
	}
	if t := f.GetStartedBefore(); t != nil {
		add("s.started_at < ?", seconds(t.AsTime()))
	}
	if t := f.GetStartedAfter(); t != nil {
		add("s.started_at >= ?", seconds(t.AsTime()))
	}
	like := func(column, value string) {
		if value != "" {
			add("LOWER(COALESCE("+column+`, '')) LIKE ? ESCAPE '\'`, "%"+escapeLike(strings.ToLower(value))+"%")
		}
	}
	like("s.title", f.GetTitle())
	like("s.model", f.GetModel())
	like("s.git_branch", f.GetBranch())
	equal := func(column, value string) {
		if value != "" {
			add(column+" = ?", value)
		}
	}
	equal("s.end_reason", f.GetEndReason())
	equal("s.user_id", f.GetUserId())
	equal("s.chat_id", f.GetChatId())
	equal("s.chat_type", f.GetChatType())
	if f.GetProvider() != "" {
		add("LOWER(COALESCE(s.billing_provider, '')) = ?", strings.ToLower(f.GetProvider()))
	}
	bound := func(expression string, low, high any) {
		if low != nil {
			add(expression+" >= ?", low)
		}
		if high != nil {
			add(expression+" <= ?", high)
		}
	}
	optional := func(value *int64) any {
		if value == nil {
			return nil
		}
		return *value
	}
	money := func(value *float64) any {
		if value == nil {
			return nil
		}
		return *value
	}
	bound("s.message_count", optional(f.MinMessages), optional(f.MaxMessages))
	bound("(s.input_tokens + s.output_tokens)", optional(f.MinTokens), optional(f.MaxTokens))
	bound("COALESCE(s.actual_cost_usd, s.estimated_cost_usd, 0)", money(f.MinCost), money(f.MaxCost))
	bound("s.tool_call_count", optional(f.MinToolCalls), optional(f.MaxToolCalls))
	return where, args
}

func (s *store) List(ctx context.Context, f *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return s.list(ctx, f, true, narrowing{})
}

func (s *store) Bare(ctx context.Context, f *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	return s.list(ctx, f, false, narrowing{})
}

// Lists the sessions holding the key as Bare does with the condition that they hold it, every one the filter matches. Those holding a goal
// read along the index of the goals, which the condition is written to match, so the other sessions of the profile are never read
func (s *store) Holding(ctx context.Context, f *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error) {
	if !plainKey(key) {
		return nil, fmt.Errorf("%q is not a valid model settings key for finding sessions. Use only letters, digits and underscores.", key)
	}
	narrow := narrowing{where: []string{configKey("s", key) + " IS NOT NULL"}}
	if key == goalKey {
		narrow.index = goalIndex
	}
	list, _, err := s.list(ctx, unlimited(f), false, narrow)
	return list, err
}

// Lists the subagents of the parents as Bare does, every one the filter matches, read along the index of the sessions by the session they
// came from, whatever profile they run on
func (s *store) Subagents(ctx context.Context, f *sessionsv1.Filter, parents []string) ([]*sessionsv1.Session, error) {
	if len(parents) == 0 {
		return nil, nil
	}
	named, err := json.Marshal(parents)
	if err != nil {
		return nil, err
	}
	list, _, err := s.list(ctx, unlimited(f), false, narrowing{where: []string{"s.parent_session_id IN (SELECT value FROM json_each(?))",
		"s.relation = '" + sessions.RelationSubagent + "'"}, args: []any{string(named)}, index: relationIndex})
	return list, err
}

// Whether the key is letters, digits and underscores alone, which a JSON path written into a statement takes as they are
func plainKey(key string) bool {
	return key != "" && !strings.ContainsFunc(key, func(c rune) bool {
		return c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9')
	})
}

// The filter without its limit and offset
func unlimited(f *sessionsv1.Filter) *sessionsv1.Filter {
	if f.GetLimit() == 0 && f.GetOffset() == 0 {
		return f
	}
	whole := proto.Clone(f).(*sessionsv1.Filter)
	whole.Limit, whole.Offset = 0, 0
	return whole
}

// What a listing reads besides what its filter matches: the conditions it adds, with their arguments, and the index it reads the sessions
// along, which a condition of the listing matches. Empty for the one the query planner picks
type narrowing struct {
	where []string
	args  []any
	index string
}

// Sessions the filter matches and the narrowing lets through, with their previews when asked. A filter of one profile is read along the index
// of its sessions in the order listed, so a page of them stops once it is full and only the sessions of the page are read for their previews
func (s *store) list(ctx context.Context, f *sessionsv1.Filter, previews bool, narrow narrowing) ([]*sessionsv1.Session, bool, error) {
	where, args := s.where(f, false)
	where, args = append(where, narrow.where...), append(args, narrow.args...)
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, false, err
	}
	defer done()
	order := "COALESCE(s.last_activity_at, s.started_at) DESC, s.started_at DESC, s.id DESC"
	if f.GetByStart() {
		order = "s.started_at DESC, s.id DESC"
	}
	selected := columns
	if previews {
		selected += ", " + previewSQL("s")
	}
	from := " FROM sessions s"
	if narrow.index != "" {
		from += " INDEXED BY " + narrow.index
	}
	query := `SELECT ` + selected + from + whereSQL(where) + ` ORDER BY ` + order
	limit := int(f.GetLimit())
	if limit > 0 {
		query += " LIMIT ? OFFSET ?"
		args = append(args, limit+1, f.GetOffset())
	}
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var list []*sessionsv1.Session
	for rows.Next() {
		if !previews {
			session, err := scan(rows)
			if err != nil {
				return nil, false, err
			}
			list = append(list, session)
			continue
		}
		var raw string
		session, err := scan(rows, &raw)
		if err != nil {
			return nil, false, err
		}
		session.Preview = preview(raw)
		list = append(list, session)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	more := limit > 0 && len(list) > limit
	if more {
		list = list[:limit]
	}
	if f.GetStatus() {
		for _, session := range list {
			if session.Status, err = status(ctx, db, session.GetId()); err != nil {
				return nil, false, err
			}
		}
	}
	s.owners(list...)
	return list, more, nil
}

// How the session's last turn went, read from its last message: an error, cut short, complete, or no messages at all
func status(ctx context.Context, q querier, id string) (string, error) {
	var role, finish, calls sql.NullString
	err := q.QueryRowContext(ctx, `SELECT role, finish_reason, tool_calls FROM messages WHERE session_id = ? AND active = 1 ORDER BY id DESC LIMIT 1`, id).
		Scan(&role, &finish, &calls)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "empty", nil
	case err != nil:
		return "", err
	case finish.String == "error" || finish.String == "agent_error" || finish.String == "content_filter":
		return "error", nil
	case role.String == "user" || role.String == "tool" || role.String == "assistant" && calls.String != "" && calls.String != "[]":
		return "interrupted", nil
	}
	return "complete", nil
}

func (s *store) SetTitle(ctx context.Context, id, title, source string) (string, error) {
	var stored string
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		var err error
		stored, err = s.setTitle(ctx, tx, id, title, source)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return stored, err
}

// Sets the title in the transaction at the authority of its source. A title held by another session is taken from it when that one is an
// earlier session of the same conversation, or an ended session that never held a message. Otherwise it is refused
func (s *store) setTitle(ctx context.Context, tx *sql.Tx, id, title, source string) (string, error) {
	title, err := sessions.SanitizeTitle(title)
	if err != nil {
		return "", err
	}
	var current, currentSource sql.NullString
	var hidden bool
	err = tx.QueryRowContext(ctx, `SELECT title, title_source, hidden <> 0 FROM sessions WHERE id = ?`, id).Scan(&current, &currentSource, &hidden)
	if errors.Is(err, sql.ErrNoRows) {
		return "", sessions.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if current.String == sessions.BotChat && hidden && title != sessions.BotChat {
		if source == sessions.TitleUser {
			return "", errors.New("This is a bot's Bot Session, which the bot finds by its name, so it can't be renamed. Make a new bot to start " +
				"fresh.")
		}
		return "", nil
	}
	if source != sessions.TitleUser && current.Valid && sessions.TitleRank(currentSource.String) >= sessions.TitleRank(source) {
		return "", nil
	}
	if title == "" {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`, id)
		return "", err
	}
	var holder string
	var ghost, retired, same bool
	err = tx.QueryRowContext(ctx, `SELECT o.id, o.message_count = 0 AND o.ended_at IS NOT NULL AND o.archived = 0 AND o.hidden = 0
		AND NOT EXISTS (SELECT 1 FROM messages m WHERE m.session_id = o.id), o.archived <> 0 AND o.hidden <> 0, o.conversation_id = me.conversation_id
		FROM sessions o JOIN sessions me ON me.id = ? WHERE o.title = ? AND o.id <> me.id AND o.profile = me.profile`, id, title).
		Scan(&holder, &ghost, &retired, &same)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return "", err
	default:
		// A Bot Session retired, archived and hidden, gives its title up to the bot's new one
		if !same && !ghost && !(title == sessions.BotChat && retired) {
			return "", fmt.Errorf("The session %s already has the title %s. Pick another title.", holder, title)
		}
		// The title is taken from the other session only while no other live process runs it
		if err := s.check(ctx, tx, holder, false); err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = NULL, title_source = NULL WHERE id = ?`, holder); err != nil {
			return "", err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ?, title_source = ? WHERE id = ?`, title, source, id); err != nil {
		return "", err
	}
	return title, nil
}

func (s *store) NextTitle(ctx context.Context, profile, base string) (string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	return nextTitle(ctx, db, profile, base)
}

// Next free title of the lineage of the base among the profile's sessions, whose titles are their own
func nextTitle(ctx context.Context, q querier, profile, base string) (string, error) {
	if head, _, ok := sessions.NumberedTitle(base); ok {
		base = head
	}
	rows, err := q.QueryContext(ctx, `SELECT title FROM sessions WHERE profile = ? AND (title = ? OR title LIKE ? ESCAPE '\')`, profile, base,
		escapeLike(base)+" #%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	highest, any := 1, false
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return "", err
		}
		any = true
		if _, n, ok := sessions.NumberedTitle(title); ok && n > highest {
			highest = n
		}
	}
	if err := rows.Err(); err != nil || !any {
		return base, err
	}
	return fmt.Sprintf("%s #%d", base, highest+1), nil
}

func (s *store) Delete(ctx context.Context, id string) ([]string, error) {
	var removed []string
	owner := ""
	err := s.write(ctx, func(tx *sql.Tx) error {
		removed = nil
		session, err := get(ctx, tx, id)
		if err != nil {
			return err
		}
		owner = session.GetProfile()
		targets, err := family(ctx, tx, []string{id})
		if err != nil {
			return err
		}
		for _, target := range targets {
			if err := s.check(ctx, tx, target, false); err != nil {
				return err
			}
		}
		if err := deleteRows(ctx, tx, targets); err != nil {
			return err
		}
		removed = targets
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(removed...)
	// A session this process owned may be among them, so what it works on is looked at again
	s.registry.Owning()
	s.registry.Deleted(ctx, s.config.In(owner), removed, "delete", id)
	return removed, nil
}

// deleteRows deletes the sessions with their messages, admissions, notices and kept background delegations, leaves the sessions cloned or
// forked from them without a parent, and deletes the prompts that no session uses any more.
func deleteRows(ctx context.Context, tx *sql.Tx, ids []string) error {
	for _, chunk := range chunks(ids) {
		marks, args := marks(len(chunk)), strings2any(chunk)
		for _, query := range []string{
			"UPDATE sessions SET parent_session_id = NULL WHERE parent_session_id IN (" + marks + ")",
			"DELETE FROM messages WHERE session_id IN (" + marks + ")",
			"DELETE FROM session_admissions WHERE session_id IN (" + marks + ")",
			"DELETE FROM session_notes WHERE session_id IN (" + marks + ")",
			"DELETE FROM session_delegations WHERE session_id IN (" + marks + ")",
			"DELETE FROM sessions WHERE id IN (" + marks + ")",
		} {
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return err
			}
		}
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM system_prompts WHERE hash NOT IN (SELECT system_prompt_hash FROM sessions WHERE system_prompt_hash IS NOT NULL)`)
	return err
}

// The sessions of the conversations the sessions are in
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

// The conversations the sessions are in and those of their subagents, theirs in turn, every session of them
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

func (s *store) Mark(ctx context.Context, mark *sessionsv1.MarkRequest) (*sessionsv1.Session, error) {
	id := mark.GetId()
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		// Marks hold for the whole conversation, so a session reads the same whichever of its parts is listed. Each part is checked, as the
		// newest one may run in another live process while an older one is listed
		scope, err := lineage(ctx, tx, id)
		if err != nil {
			return err
		}
		for _, member := range scope {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
		}
		set := func(assignments string, args ...any) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET `+assignments+` WHERE id IN (`+marks(len(scope))+`)`, append(args, strings2any(scope)...)...)
			return err
		}
		if mark.Pinned != nil {
			if err := set(`pinned = ?`, boolInt(mark.GetPinned())); err != nil {
				return err
			}
			// Pinning brings a hidden session back into the lists, save a Bot Session, which stays hidden
			var botChat bool
			if err := tx.QueryRowContext(ctx, `SELECT hidden <> 0 AND COALESCE(title, '') = ? FROM sessions WHERE id = ?`, sessions.BotChat, id).Scan(&botChat); err != nil {
				return err
			}
			if mark.GetPinned() && !botChat && mark.Hidden == nil {
				if err := set(`hidden = 0`); err != nil {
					return err
				}
			}
		}
		if mark.Archived != nil {
			if err := set(`archived = ?, auto_archived = 0`, boolInt(mark.GetArchived())); err != nil {
				return err
			}
		}
		if mark.Hidden != nil {
			if err := set(`hidden = ?`, boolInt(mark.GetHidden())); err != nil {
				return err
			}
		}
		if mark.GetRead() {
			if err := set(`last_read_at = ?`, now()); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.changed(id)
	return s.Get(ctx, id)
}

func (s *store) Update(ctx context.Context, id string, change sessions.Change) error {
	var sets []string
	var args []any
	set := func(column string, value *string) {
		if value != nil {
			sets = append(sets, column+" = NULLIF(?, '')")
			args = append(args, *value)
		}
	}
	set("model", change.Model)
	set("billing_provider", change.Provider)
	set("billing_base_url", change.BaseURL)
	set("cwd", change.Directory)
	set("git_branch", change.GitBranch)
	set("git_repo_root", change.GitRoot)
	if change.Surface != nil && strings.TrimSpace(*change.Surface) != "" {
		sets = append(sets, "surface = ?")
		args = append(args, surfaceName(*change.Surface))
	}
	// Columns that keep an empty value as it is, as none of them is ever unknown
	plain := func(column string, value *string) {
		if value != nil {
			sets = append(sets, column+" = ?")
			args = append(args, *value)
		}
	}
	plain("account", change.Account)
	plain("effort", change.Effort)
	plain("speed", change.Speed)
	plain("route_from", change.RouteFrom)
	if change.Activity != nil {
		sets = append(sets, "last_activity_description = NULLIF(?, '')", "last_activity_at = MAX(COALESCE(last_activity_at, 0), ?)")
		args = append(args, *change.Activity, now())
	}
	if change.Yolo != nil {
		sets = append(sets, "yolo = ?")
		args = append(args, boolInt(*change.Yolo))
	}
	if peer := change.Peer; peer != nil {
		sets = append(sets, "user_id = COALESCE(NULLIF(?, ''), user_id)", "session_key = COALESCE(NULLIF(?, ''), session_key)",
			"chat_id = COALESCE(NULLIF(?, ''), chat_id)", "chat_type = COALESCE(NULLIF(?, ''), chat_type)", "thread_id = COALESCE(NULLIF(?, ''), thread_id)",
			"display_name = COALESCE(NULLIF(?, ''), display_name)", "origin_json = COALESCE(NULLIF(?, ''), origin_json)")
		args = append(args, peer.GetUserId(), peer.GetSessionKey(), peer.GetChatId(), peer.GetChatType(), peer.GetThreadId(), peer.GetDisplayName(),
			peer.GetOrigin())
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		if len(sets) > 0 {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET `+strings.Join(sets, ", ")+` WHERE id = ?`, append(args, id)...); err != nil {
				return err
			}
		}
		if len(change.ModelConfig) == 0 {
			return nil
		}
		return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			for key, value := range change.ModelConfig {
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
		})
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// Rewrites the model settings of the session in the transaction with the edit, each key kept as it was written unless the edit changes it
func reconfigure(ctx context.Context, tx *sql.Tx, id string, edit func(merged map[string]json.RawMessage) error) error {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT model_config FROM sessions WHERE id = ?`, id).Scan(&raw); errors.Is(err, sql.ErrNoRows) {
		return sessions.ErrNotFound
	} else if err != nil {
		return err
	}
	merged := map[string]json.RawMessage{}
	if raw.Valid && raw.String != "" {
		if err := json.Unmarshal([]byte(raw.String), &merged); err != nil {
			merged = map[string]json.RawMessage{}
		}
	}
	if err := edit(merged); err != nil {
		return err
	}
	var text any
	if len(merged) > 0 {
		data, err := json.Marshal(merged)
		if err != nil {
			return err
		}
		text = string(data)
	}
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET model_config = ? WHERE id = ?`, text, id)
	return err
}

func (s *store) Swap(ctx context.Context, id, key, field, expected string, value any) (bool, error) {
	swapped := false
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, true); err != nil {
			return err
		}
		swapped = false
		return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			var current map[string]any
			if kept, ok := merged[key]; ok {
				if err := json.Unmarshal(kept, &current); err != nil {
					current = nil
				}
			}
			if stamp, _ := current[field].(string); stamp != expected {
				return nil
			}
			if value == nil {
				delete(merged, key)
			} else {
				data, err := json.Marshal(value)
				if err != nil {
					return err
				}
				merged[key] = data
			}
			swapped = true
			return nil
		})
	})
	if err != nil {
		return false, err
	}
	if swapped {
		s.changed(id)
	}
	return swapped, nil
}

func (s *store) Configure(ctx context.Context, id string, values map[string]any, bare *bool, fixed bool) (*sessions.Overrides, error) {
	var stored *sessions.Overrides
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		return reconfigure(ctx, tx, id, func(merged map[string]json.RawMessage) error {
			current := &sessions.Overrides{}
			if kept, ok := merged[sessions.OverridesKey]; ok {
				if err := json.Unmarshal(kept, current); err != nil {
					current = &sessions.Overrides{}
				}
			}
			next := current.Merge(nil, bare)
			if fixed {
				next = next.Fix(values)
			} else {
				next = next.Merge(values, nil)
			}
			data, err := json.Marshal(next)
			if err != nil {
				return err
			}
			merged[sessions.OverridesKey] = data
			stored = next
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	s.changed(id)
	return stored, nil
}

// Moves the whole conversation and its subagents' conversations, each title the profile holds already numbered on from the highest of its
// lineage there
func (s *store) Move(ctx context.Context, id, profile string) error {
	var moved []string
	err := s.write(ctx, func(tx *sql.Tx) error {
		if _, err := get(ctx, tx, id); err != nil {
			return err
		}
		var err error
		if moved, err = family(ctx, tx, []string{id}); err != nil {
			return err
		}
		for _, member := range moved {
			if err := s.check(ctx, tx, member, false); err != nil {
				return err
			}
			var title sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = ?`, member).Scan(&title); err != nil {
				return err
			}
			if title.Valid {
				var taken int
				err := tx.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE profile = ? AND title = ? AND id <> ?`, profile, title.String, member).Scan(&taken)
				switch {
				case err == nil:
					next, err := nextTitle(ctx, tx, profile, title.String)
					if err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE id = ?`, next, member); err != nil {
						return err
					}
				case !errors.Is(err, sql.ErrNoRows):
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET profile = ? WHERE id = ?`, profile, member); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		s.changed(moved...)
		// A session this process owns is of another profile now, so what it works on is looked at again
		s.registry.Owning()
	}
	return err
}

func (s *store) Clear(ctx context.Context, profile string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		// No session another live process runs is removed from under it
		if err := s.checkProfile(ctx, tx, profile); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT id FROM sessions WHERE profile = ?`, profile)
		if err != nil {
			return err
		}
		ids, err := collect(rows)
		if err != nil {
			return err
		}
		if err := deleteRows(ctx, tx, ids); err != nil {
			return err
		}
		return purgeIdentity(ctx, tx, profile)
	})
	if err == nil {
		s.changed()
		// Sessions this process owned may be among them, so what it works on is looked at again
		s.registry.Owning()
	}
	return s.failed(err)
}

func (s *store) End(ctx context.Context, id, reason string) error {
	if !sessions.Boundary(reason) && reason != sessions.EndImported {
		return fmt.Errorf("%s does not end a conversation.", reason)
	}
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`, now(), reason, id)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) Reopen(ctx context.Context, id string) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET ended_at = NULL, end_reason = NULL WHERE id = ? AND ended_at IS NOT NULL
			AND COALESCE(end_reason, '') <> ?`, id, sessions.EndCompression)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func (s *store) Branch(ctx context.Context, branch *sessionsv1.BranchRequest) (*sessionsv1.Session, error) {
	child := newID(time.Now())
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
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
		// The clone is a new session of whoever makes it, made and had where they ask from, with the source's messages, own settings and
		// prompt. It keeps none of what says who has the source: not its chat, its hand-over, its client's shell, its owner or its marks;
		// not its goal, which stays with the session that set it. Nor the accounts the source is on, so it is on none and counts on none
		// until it runs and its own choice gives it one
		made := surfaceName(branch.GetSource())
		if _, err := tx.ExecContext(ctx, `INSERT INTO sessions (id, profile, source, surface, created_by, relation, conversation_id, model, model_config,
			system_prompt_hash, tool_names, parent_session_id, started_at, cwd, git_branch, git_repo_root, billing_provider, billing_base_url, effort,
			speed, yolo)
			SELECT ?, profile, ?, ?, ?, ?, ?, model, CASE WHEN json_valid(model_config) THEN json_remove(model_config, '$.`+goalKey+`',
			'$.`+sessions.SeatsKey+`', '$.`+sessions.ClientKey+`') ELSE NULL END, system_prompt_hash, tool_names, id, ?, cwd, git_branch, git_repo_root,
			billing_provider, billing_base_url, effort, speed, yolo FROM sessions WHERE id = ?`, child, made, made, s.self(), sessions.RelationBranch, child, now(),
			parent.GetId()); err != nil {
			return err
		}
		before := branch.GetBefore()
		if before == 0 {
			before = 1 << 62
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name, timestamp, token_count,
			finish_reason, reasoning, failed, payload, active, compacted, summary, api_content, display_kind, model_only, message_uid, absorbed_message_uids,
			platform_message_id, observed)
			SELECT ?, role, content, tool_calls, tool_call_id, tool_name, timestamp, token_count, finish_reason, reasoning, failed, payload, active, compacted,
			summary, api_content, display_kind, model_only, message_uid, absorbed_message_uids, NULL, observed
			FROM messages WHERE session_id = ? AND (active = 1 OR compacted = 1) AND id < ? ORDER BY id`, child, parent.GetId(), before); err != nil {
			return err
		}
		if err := recount(ctx, tx, child); err != nil {
			return err
		}
		if title := strings.TrimSpace(branch.GetTitle()); title != "" {
			_, err := s.setTitle(ctx, tx, child, title, sessions.TitleUser)
			return err
		}
		next, err := nextTitle(ctx, tx, parent.GetProfile(), cmp.Or(parent.GetTitle(), "clone"))
		if err != nil {
			return err
		}
		_, err = s.setTitle(ctx, tx, child, next, sessions.TitleDerived)
		return err
	})
	if err != nil {
		return nil, err
	}
	s.changed(child)
	return s.Get(ctx, child)
}

// Counts the session's active messages and tool calls again into its record
func recount(ctx context.Context, tx *sql.Tx, id string) error {
	_, err := tx.ExecContext(ctx, `UPDATE sessions SET
		message_count = (SELECT COUNT(*) FROM messages WHERE session_id = ?1 AND active = 1),
		tool_call_count = COALESCE((SELECT SUM(json_array_length(tool_calls)) FROM messages WHERE session_id = ?1 AND active = 1 AND json_valid(tool_calls)), 0)
		WHERE id = ?1`, id)
	return err
}

func (s *store) RecordUsage(ctx context.Context, id string, billed sessions.Billing, task string, usage *sessionsv1.Usage) error {
	err := s.writeWithin(ctx, transcriptPatience, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		var provider, base sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT billing_provider, billing_base_url FROM sessions WHERE id = ?`, id).Scan(&provider, &base); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return sessions.ErrNotFound
			}
			return err
		}
		// Calls run on a provider of their own, such as those of a helper task, are kept under it, any other under the session's
		if billed.Provider != "" {
			provider.String, base.String = billed.Provider, billed.BaseURL
		}
		unpriced, included := priced(usage)
		at := now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_model_usage (session_id, model, billing_provider, billing_base_url, task, api_call_count,
			input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, reasoning_tokens, estimated_cost_usd, actual_cost_usd, unpriced_calls,
			included_calls, first_seen, last_seen)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (session_id, model, billing_provider, billing_base_url, task) DO UPDATE SET
			api_call_count = api_call_count + excluded.api_call_count, input_tokens = input_tokens + excluded.input_tokens,
			output_tokens = output_tokens + excluded.output_tokens, cache_read_tokens = cache_read_tokens + excluded.cache_read_tokens,
			cache_write_tokens = cache_write_tokens + excluded.cache_write_tokens, reasoning_tokens = reasoning_tokens + excluded.reasoning_tokens,
			estimated_cost_usd = estimated_cost_usd + excluded.estimated_cost_usd, actual_cost_usd = actual_cost_usd + excluded.actual_cost_usd,
			unpriced_calls = unpriced_calls + excluded.unpriced_calls, included_calls = included_calls + excluded.included_calls,
			last_seen = excluded.last_seen`,
			id, cmp.Or(billed.Model, "unknown"), provider.String, base.String, task, usage.GetApiCalls(), usage.GetInput(), usage.GetOutput(),
			usage.GetCacheRead(), usage.GetCacheWrite(), usage.GetReasoning(), usage.GetEstimatedCost(), usage.GetActualCost(), unpriced, included,
			at, at); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET api_call_count = api_call_count + ?, input_tokens = input_tokens + ?,
			output_tokens = output_tokens + ?, cache_read_tokens = cache_read_tokens + ?, cache_write_tokens = cache_write_tokens + ?,
			reasoning_tokens = reasoning_tokens + ?, estimated_cost_usd = COALESCE(estimated_cost_usd, 0) + ?, actual_cost_usd = COALESCE(actual_cost_usd, 0) + ?,
			cost_status = COALESCE(NULLIF(?, ''), cost_status), cost_source = COALESCE(NULLIF(?, ''), cost_source),
			pricing_version = COALESCE(NULLIF(?, ''), pricing_version) WHERE id = ?`,
			usage.GetApiCalls(), usage.GetInput(), usage.GetOutput(), usage.GetCacheRead(), usage.GetCacheWrite(), usage.GetReasoning(), usage.GetEstimatedCost(),
			usage.GetActualCost(), usage.GetCostStatus(), usage.GetCostSource(), usage.GetPricingVersion(), id)
		return err
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

// Runs one statement that must change the session, which is not found otherwise, refused while another live process runs it
func (s *store) change(ctx context.Context, id, query string, args ...any) error {
	err := s.write(ctx, func(tx *sql.Tx) error {
		if err := s.check(ctx, tx, id, false); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 0 {
			return sessions.ErrNotFound
		}
		return nil
	})
	if err == nil {
		s.changed(id)
	}
	return err
}

func whereSQL(where []string) string {
	if len(where) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(where, " AND ")
}

func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func strings2any(values []string) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

func collect(rows *sql.Rows) ([]string, error) {
	defer rows.Close()
	var out []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	return out, rows.Err()
}

// Groups of ids small enough for one IN list
func chunks(ids []string) [][]string {
	var out [][]string
	for len(ids) > 0 {
		n := min(len(ids), 900)
		out = append(out, ids[:n])
		ids = ids[n:]
	}
	return out
}

func boolInt(on bool) int {
	if on {
		return 1
	}
	return 0
}

// Text as a LIKE pattern matches it literally, with backslash escapes
func escapeLike(text string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(text)
}
