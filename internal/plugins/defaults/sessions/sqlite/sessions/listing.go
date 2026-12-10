package sessions

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// configKey returns an SQL expression reading key from alias.model_config JSON, or NULL if absent or invalid JSON.
func configKey(alias, key string) string {
	return "json_extract(CASE WHEN json_valid(" + alias + ".model_config) THEN " + alias + ".model_config ELSE '{}' END, '$." + key + "')"
}

// continuedSQL matches sessions superseded by a compression continuation. Listings surface only the latest continuation.
func continuedSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM sessions c WHERE c.parent_session_id = ` + alias + `.id AND c.relation = '` + sessions.RelationContinuation + `')`
}

// supersededSQL matches local receipt segments superseded by a later non-continuation child of a reset-ended parent (upstream
// local_lineage_index, exclude_superseded_segments).
func supersededSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM session_receipt_segments g JOIN session_receipt_segments n ON n.owner_id = g.owner_id AND n.position > g.position
		JOIN sessions r ON r.id = n.segment_id JOIN sessions p ON p.id = r.parent_session_id WHERE g.segment_id = ` + alias + `.id
		AND r.relation <> '` + sessions.RelationContinuation + `' AND p.end_reason = '` + sessions.EndReset + `')`
}

// ownedSQL returns an SQL condition and arguments matching sessions owned by any key in keys.
func ownedSQL(alias string, keys []string) (string, []any) {
	if len(keys) == 0 {
		return "0", nil
	}
	// owner <> '' enables SQLite's partial index idx_sessions_owner.
	return alias + ".owner <> '' AND " + alias + ".owner IN (" + marks(len(keys)) + ")", strings2any(keys)
}

// where builds SQL WHERE clauses and arguments for f over alias s. With upkeep set, listing defaults (archived, hidden, subagent, empty,
// superseded) are omitted.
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
		// Archived views still include hidden sessions so users can locate and restore them.
		if !f.GetIncludeHidden() && !f.GetOnlyArchived() {
			add("s.hidden = 0")
		}
		// Exclude subagent conversations regardless of per-segment source (upstream _session_filter_where).
		if !f.GetIncludeChildren() && !s.config.GetBool(sessionsconfig.ShowSubagents) {
			add("s.source <> 'subagent'")
			add("NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id = s.conversation_id AND r.relation = '" + sessions.RelationSubagent + "')")
		}
		// Treat sessions with admitted ledger entries as non-empty even before message insertion commits (upstream sql_common.py:204-217).
		if !f.GetIncludeEmpty() {
			add("(s.message_count > 0 OR s.title IS NOT NULL OR s.pinned = 1 OR EXISTS (SELECT 1 FROM admissions a WHERE a.session_id = s.id))")
		}
		if len(f.GetIds()) == 0 {
			add("NOT " + continuedSQL("s"))
			// Show only post-reset segments for local conversations reset cleanly via receipt segments (upstream exclude_superseded_segments).
			add("NOT " + supersededSQL("s"))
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
	if dir := f.GetDirectory(); strings.TrimSpace(dir) != "" {
		clause, values := folderClause("s.cwd", dir)
		add(clause, values...)
	}
	// Match substring against git_repo_root or fallback cwd.
	if workspace := strings.ToLower(strings.TrimSpace(f.GetWorkspace())); workspace != "" {
		add(`LOWER(COALESCE(NULLIF(s.git_repo_root, ''), s.cwd, '')) LIKE ? ESCAPE '\'`, "%"+escapeLike(workspace)+"%")
	}
	// Match exact git_repo_root, or match cwd tree when git_repo_root is empty (supporting forward and back slashes).
	if raw := f.GetWorkspaceKey(); strings.TrimSpace(raw) != "" {
		key := cmp.Or(strings.TrimRight(raw, `/\`), raw)
		clause, values := folderClause("s.cwd", raw)
		add(`(s.git_repo_root = ? OR (COALESCE(s.git_repo_root, '') = '' AND `+clause+`))`, append([]any{key}, values...)...)
	}
	if words := strings.ToLower(strings.TrimSpace(f.GetSearch())); words != "" {
		clause, values := searchClause(words)
		add(clause, values...)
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
	// Applying MinMessages across any segment in the conversation when listing (upstream _LINEAGE_MESSAGE_FLOOR_SQL), and per-session for
	// upkeep sweeps.
	if f.MinMessages != nil && !upkeep {
		add(`(s.message_count >= ? OR (s.conversation_id <> '' AND EXISTS (SELECT 1 FROM sessions w WHERE w.conversation_id = s.conversation_id
			AND w.message_count >= ?)))`, *f.MinMessages, *f.MinMessages)
		bound("s.message_count", nil, optional(f.MaxMessages))
	} else {
		bound("s.message_count", optional(f.MinMessages), optional(f.MaxMessages))
	}
	bound("(s.input_tokens + s.output_tokens)", optional(f.MinTokens), optional(f.MaxTokens))
	bound("COALESCE(s.actual_cost_usd, s.estimated_cost_usd, 0)", money(f.MinCost), money(f.MaxCost))
	bound("s.tool_call_count", optional(f.MinToolCalls), optional(f.MaxToolCalls))
	return where, args
}

// folderClause matches exact path or descendants under either slash separator, escaping LIKE wildcards.
func folderClause(column, folder string) (string, []any) {
	prefix := strings.TrimRight(folder, `/\`)
	if prefix == "" {
		return column + ` LIKE ? ESCAPE '\'`, []any{escapeLike(folder) + "%"}
	}
	return `(` + column + ` = ? OR ` + column + ` LIKE ? ESCAPE '\' OR ` + column + ` LIKE ? ESCAPE '\')`,
		[]any{prefix, escapeLike(prefix) + "/%", escapeLike(prefix) + `\\%`}
}

// searchClause matches lowercase query text against any conversation member ID/title (including alphanumeric-normalized titles) or preview.
func searchClause(words string) (string, []any) {
	needle := "%" + escapeLike(words) + "%"
	member := `LOWER(c.id) LIKE ? ESCAPE '\' OR LOWER(COALESCE(c.title, '')) LIKE ? ESCAPE '\'`
	values := []any{needle, needle}
	if compact := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return r
		}
		return -1
	}, words); compact != "" {
		member += ` OR REPLACE(REPLACE(REPLACE(REPLACE(LOWER(COALESCE(c.title, '')), '-', ''), '_', ''), '.', ''), ' ', '') LIKE ? ESCAPE '\'`
		values = append(values, "%"+escapeLike(compact)+"%")
	}
	return `(EXISTS (SELECT 1 FROM sessions c WHERE c.conversation_id = s.conversation_id AND (` + member + `)) OR LOWER(` + previewSQL("s") +
		`) LIKE ? ESCAPE '\')`, append(values, needle)
}

func (s *store) List(ctx context.Context, f *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	// Flush queued usage deltas before listing so totals match committed messages (upstream list_sessions_rich flush_for_read).
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	return s.list(ctx, f, true, narrowing{})
}

func (s *store) Bare(ctx context.Context, f *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	// Flush queued usage deltas so bare rows reflect committed totals.
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	return s.list(ctx, f, false, narrowing{})
}

// Holding lists unpaginated sessions matching f that define key in model_config, using the dedicated partial index when available.
func (s *store) Holding(ctx context.Context, f *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error) {
	if !plainKey(key) {
		return nil, fmt.Errorf("%q is not a valid model_config key. Use only letters, digits, and underscores", key)
	}
	narrow := narrowing{where: []string{configKey("s", key) + " IS NOT NULL"}}
	// Using the indexed key condition when listing without explicit IDs avoids scanning continuation rows (non-continued sessions already exclude end_reason='compression').
	if len(f.GetIds()) == 0 && slices.Contains(keyedIndexes(s.indexedKeys()...), key) {
		narrow.where = append(narrow.where, "COALESCE(s.end_reason, '') <> 'compression'")
		narrow.index = keyIndexName(key)
	}
	list, _, err := s.list(ctx, unlimited(f), false, narrow)
	return list, err
}

// SubagentsOf lists unpaginated subagent sessions under parents matching f using the parent-relation index.
func (s *store) SubagentsOf(ctx context.Context, f *sessionsv1.Filter, parents []string) ([]*sessionsv1.Session, error) {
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

// plainKey reports whether key contains only ASCII letters, digits, and underscores (safe to interpolate into SQL JSON paths).
func plainKey(key string) bool {
	return key != "" && !strings.ContainsFunc(key, func(c rune) bool {
		return c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9')
	})
}

func unlimited(f *sessionsv1.Filter) *sessionsv1.Filter {
	if f.GetLimit() == 0 && f.GetOffset() == 0 {
		return f
	}
	out := proto.Clone(f).(*sessionsv1.Filter)
	out.Limit, out.Offset = 0, 0
	return out
}

// narrowing adds extra SQL conditions, an optional index hint, and a primary sort prefix to list.
type narrowing struct {
	where    []string
	args     []any
	index    string
	rank     string
	rankArgs []any
}

// list executes a filtered session query with optional previews, pinned overflow (Filter.KeepPins), statuses, and compression-chain titles.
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
	if narrow.rank != "" {
		order = narrow.rank + ", " + order
		args = append(args, narrow.rankArgs...)
	}
	from := " FROM sessions s"
	if narrow.index != "" {
		from += " INDEXED BY " + narrow.index
	}
	query := `SELECT ` + listedColumns(previews) + from + whereSQL(where) + ` ORDER BY ` + order
	limit := int(f.GetLimit())
	if limit > 0 {
		query += " LIMIT ? OFFSET ?"
		args = append(args, limit+1, f.GetOffset())
	}
	list, err := listRows(ctx, db, previews, query, args...)
	if err != nil {
		return nil, false, err
	}
	more := limit > 0 && len(list) > limit
	if more {
		list = list[:limit]
	}
	if f.GetKeepPins() {
		pinned, err := s.missedPins(ctx, db, f, previews, narrow, list)
		if err != nil {
			return nil, false, err
		}
		list = append(list, pinned...)
	}
	if f.GetStatus() {
		ids := make([]string, len(list))
		for i, session := range list {
			ids[i] = session.GetId()
		}
		found, err := statuses(ctx, db, ids)
		if err != nil {
			return nil, false, err
		}
		for _, session := range list {
			session.Status = found[session.GetId()]
		}
	}
	if err := chainTitles(ctx, db, list); err != nil {
		return nil, false, err
	}
	s.owners(list...)
	return list, more, nil
}

// missedPins fetches pinned sessions matching f and narrow (including archived sessions) omitted from page.
func (s *store) missedPins(ctx context.Context, q querier, f *sessionsv1.Filter, previews bool, narrow narrowing,
	page []*sessionsv1.Session) ([]*sessionsv1.Session, error) {
	pins := cloneFilter(f)
	pins.IncludeArchived, pins.Limit, pins.Offset = true, 0, 0
	where, args := s.where(pins, false)
	where, args = append(append(where, narrow.where...), "s.pinned = 1"), append(args, narrow.args...)
	from := " FROM sessions s"
	if narrow.index != "" {
		from += " INDEXED BY " + narrow.index
	}
	found, err := listRows(ctx, q, previews, `SELECT `+listedColumns(previews)+from+whereSQL(where)+` ORDER BY s.started_at DESC, s.id DESC`, args...)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, session := range page {
		seen[session.GetId()] = true
	}
	return slices.DeleteFunc(found, func(session *sessionsv1.Session) bool { return seen[session.GetId()] }), nil
}

func listedColumns(previews bool) string {
	if previews {
		return columns + ", " + previewSQL("s")
	}
	return columns
}

func listRows(ctx context.Context, q querier, previews bool, query string, args ...any) ([]*sessionsv1.Session, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*sessionsv1.Session
	for rows.Next() {
		var raw string
		var extra []any
		if previews {
			extra = append(extra, &raw)
		}
		session, err := scan(rows, extra...)
		if err != nil {
			return nil, err
		}
		if previews {
			session.Preview = preview(raw)
		}
		list = append(list, session)
	}
	return list, rows.Err()
}

// chainTitles populates missing titles on listed continuation tips from the nearest titled ancestor in their compression chain without
// altering TitleSource (upstream session_list.project_compression_tips).
func chainTitles(ctx context.Context, q querier, list []*sessionsv1.Session) error {
	for _, session := range list {
		if session.GetTitle() != "" || session.GetRelation() != sessions.RelationContinuation {
			continue
		}
		chain, err := compressionLineage(ctx, q, session.GetId())
		if err != nil {
			return err
		}
		for i := slices.Index(chain, session.GetId()) - 1; i >= 0; i-- {
			var title sql.NullString
			if err := q.QueryRowContext(ctx, `SELECT title FROM sessions WHERE id = ?`, chain[i]).Scan(&title); err != nil {
				return err
			}
			if title.String != "" {
				session.Title = title.String
				break
			}
		}
	}
	return nil
}

func (s *store) Statuses(ctx context.Context, ids []string) (map[string]string, error) {
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return statuses(ctx, db, ids)
}

// statuses computes sessions.TurnStatus from the latest message row (of any visibility) per non-empty session ID. Sessions without rows
// default to sessions.StatusEmpty.
func statuses(ctx context.Context, q querier, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		if id != "" {
			out[id] = sessions.StatusEmpty
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	asked, err := storedIDs(slices.Sorted(maps.Keys(out)))
	if err != nil {
		return nil, err
	}
	rows, err := q.QueryContext(ctx, `SELECT m.session_id, m.role, COALESCE(m.tool_calls, '') NOT IN ('', '[]'), COALESCE(m.finish_reason, '')
		FROM messages m JOIN (SELECT session_id, MAX(id) AS last FROM messages WHERE session_id IN (SELECT value FROM json_each(?))
		GROUP BY session_id) latest ON m.id = latest.last`, asked)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, roleText, finish string
		var calls bool
		if err := rows.Scan(&id, &roleText, &calls, &finish); err != nil {
			return nil, err
		}
		out[id] = sessions.TurnStatus(role(roleText), calls, finish)
	}
	return out, rows.Err()
}

func (s *store) Count(ctx context.Context, f *sessionsv1.Filter) (int, error) {
	where, args := s.where(f, false)
	db, done, err := s.read(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions s`+whereSQL(where), args...).Scan(&n)
	return n, err
}

func (s *store) AtLeast(ctx context.Context, profile string, n int) (bool, error) {
	if n <= 0 {
		return true, nil
	}
	scope, args := "", []any{}
	if profile != "" {
		scope, args = " WHERE profile = ?", append(args, profile)
	}
	db, done, err := s.read(ctx)
	if err != nil {
		return false, err
	}
	defer done()
	// Stop scanning once n matching rows are reached.
	var found int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM sessions`+scope+` LIMIT ?)`, append(args, n)...).Scan(&found)
	return found >= n, err
}

func (s *store) BySource(ctx context.Context, f *sessionsv1.Filter) (map[string]int, error) {
	where, args := s.where(f, false)
	db, done, err := s.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	// Group empty source values under the default surface name.
	rows, err := db.QueryContext(ctx, `SELECT COALESCE(NULLIF(s.source, ''), ?) AS named, COUNT(*) FROM sessions s`+whereSQL(where)+` GROUP BY named`,
		append([]any{surfaceName("")}, args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var source string
		var n int
		if err := rows.Scan(&source, &n); err != nil {
			return nil, err
		}
		out[source] = n
	}
	return out, rows.Err()
}

// byIDLimit caps ByID results when Filter.Limit is unset.
const byIDLimit = 20

func (s *store) ByID(ctx context.Context, text string, f *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	needle := strings.ToLower(strings.TrimSpace(text))
	if needle == "" || f.GetLimit() < 0 {
		return nil, nil
	}
	// Disabling KeepPins ensures Limit strictly caps the result count.
	ask := cloneFilter(f)
	ask.Limit, ask.Offset, ask.KeepPins = cmp.Or(ask.GetLimit(), byIDLimit), 0, false
	// Match across any segment in the conversation, ranking exact matches first, prefix matches second, and substring matches last.
	member := `SELECT 1 FROM sessions c WHERE c.conversation_id = s.conversation_id AND LOWER(c.id) `
	list, _, err := s.list(ctx, ask, true, narrowing{
		where:    []string{`EXISTS (` + member + `LIKE ? ESCAPE '\')`},
		args:     []any{"%" + escapeLike(needle) + "%"},
		rank:     `CASE WHEN EXISTS (` + member + `= ?) THEN 0 WHEN EXISTS (` + member + `LIKE ? ESCAPE '\') THEN 1 ELSE 2 END`,
		rankArgs: []any{needle, escapeLike(needle) + "%"},
	})
	if err != nil {
		return nil, err
	}
	return list, nil
}
