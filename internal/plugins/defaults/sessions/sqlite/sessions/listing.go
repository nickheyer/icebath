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

// configKey returns an SQL expression that reads the key from the JSON model settings in the session row under the alias. The expression is
// NULL when the settings are not valid JSON or do not have the key.
func configKey(alias, key string) string {
	return "json_extract(CASE WHEN json_valid(" + alias + ".model_config) THEN " + alias + ".model_config ELSE '{}' END, '$." + key + "')"
}

// continuedSQL returns an SQL condition that matches the session row under the alias when a compression continued that session in a later
// session. Listings show the newest continuation instead of such a session.
func continuedSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM sessions c WHERE c.parent_session_id = ` + alias + `.id AND c.relation = '` + sessions.RelationContinuation + `')`
}

// supersededSQL returns an SQL condition that matches the session row under the alias when it is a segment of a local conversation that a
// later reset started over: a later segment of the same receipt is a session made from a session that ended as a reset, and no
// continuation of a summary. Such a conversation lists once, at its segments after the last reset, as its delete takes every segment
// (upstream local_lineage_index, exclude_superseded_segments)
func supersededSQL(alias string) string {
	return `EXISTS (SELECT 1 FROM session_receipt_segments g JOIN session_receipt_segments n ON n.owner_id = g.owner_id AND n.position > g.position
		JOIN sessions r ON r.id = n.segment_id JOIN sessions p ON p.id = r.parent_session_id WHERE g.segment_id = ` + alias + `.id
		AND r.relation <> '` + sessions.RelationContinuation + `' AND p.end_reason = '` + sessions.EndReset + `')`
}

// ownedSQL returns an SQL condition, with its arguments, that matches the session row under the alias when one of the live process keys
// owns that session. When no process is live, the condition never matches.
func ownedSQL(alias string, keys []string) (string, []any) {
	if len(keys) == 0 {
		return "0", nil
	}
	// The owner <> '' term lets SQLite use the partial index idx_sessions_owner.
	return alias + ".owner <> '' AND " + alias + ".owner IN (" + marks(len(keys)) + ")", strings2any(keys)
}

// where returns the SQL conditions and arguments for a filter over the sessions alias s. With upkeep set, the listing defaults for
// archived, hidden, subagent, empty and continued sessions do not apply.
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
		// The archived view shows hidden sessions too, so a conversation archived while hidden can be found and taken back
		if !f.GetIncludeHidden() && !f.GetOnlyArchived() {
			add("s.hidden = 0")
		}
		// The subagent made every session in a subagent conversation. A conversation whose first session started as a subagent stays out
		// too, whatever source it was made with (upstream _session_filter_where, the _delegate_from marker)
		if !f.GetIncludeChildren() && !s.config.GetBool(sessionsconfig.ShowSubagents) {
			add("s.source <> 'subagent'")
			add("NOT EXISTS (SELECT 1 FROM sessions r WHERE r.id = s.conversation_id AND r.relation = '" + sessions.RelationSubagent + "')")
		}
		// An input the ledger admitted is durable before its message row lands, so a session with one is no empty session a launch left
		// behind, also after a restart between the two (upstream sql_common.py:204-217)
		if !f.GetIncludeEmpty() {
			add("(s.message_count > 0 OR s.title IS NOT NULL OR s.pinned = 1 OR EXISTS (SELECT 1 FROM admissions a WHERE a.session_id = s.id))")
		}
		if len(f.GetIds()) == 0 {
			add("NOT " + continuedSQL("s"))
			// A local conversation that a reset started over lists once, at its segments after the last reset, as its delete takes every
			// segment (upstream exclude_superseded_segments)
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
	// The repository root, otherwise the folder, matches when it contains the words. A last path part equal to the words also contains them
	if workspace := strings.ToLower(strings.TrimSpace(f.GetWorkspace())); workspace != "" {
		add(`LOWER(COALESCE(NULLIF(s.git_repo_root, ''), s.cwd, '')) LIKE ? ESCAPE '\'`, "%"+escapeLike(workspace)+"%")
	}
	// The workspace key matches a session whose repository root is the key, or one with no repository root whose folder is the key or a
	// folder under it with either separator, so a Windows folder matches too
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
	// A listing counts the fewest messages over the whole conversation, as it shows a compressed conversation at a tip that holds only what
	// the summary carried: the listed session holds them, or another session of its conversation does (upstream _LINEAGE_MESSAGE_FLOOR_SQL).
	// A prune or archive counts the session it takes, as upstream's housekeeping filter does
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

// folderClause returns the SQL condition, with its arguments, that the path column holds the folder or a path under it with either
// separator. Separators at the end of the folder do not count, and a folder of separators alone is the root of its disk, which every path
// under it starts with. A path character that LIKE reads as a wildcard matches only itself
func folderClause(column, folder string) (string, []any) {
	prefix := strings.TrimRight(folder, `/\`)
	if prefix == "" {
		return column + ` LIKE ? ESCAPE '\'`, []any{escapeLike(folder) + "%"}
	}
	return `(` + column + ` = ? OR ` + column + ` LIKE ? ESCAPE '\' OR ` + column + ` LIKE ? ESCAPE '\')`,
		[]any{prefix, escapeLike(prefix) + "/%", escapeLike(prefix) + `\\%`}
}

// searchClause returns the SQL condition, with its arguments, of the search words in lower case over the sessions alias s: the id or the
// title of any session of the conversation contains the words, or the first prompt of the listed session does. A title also matches with
// its dashes, underscores, periods and spaces taken out against the words with every character that is not a letter or a number taken out,
// so the words an94 find the title AN-94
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
	// The records carry the usage totals, so the deltas queued before the read are written first, waiting at most sessions.UsageFlushWait
	// (upstream list_sessions_rich flush_for_read)
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	return s.list(ctx, f, true, narrowing{})
}

func (s *store) Bare(ctx context.Context, f *sessionsv1.Filter) ([]*sessionsv1.Session, bool, error) {
	// The records carry the usage totals, so the deltas queued before the read are written first, as for List
	s.FlushUsage(ctx, sessions.UsageFlushWait)
	return s.list(ctx, f, false, narrowing{})
}

// Holding lists, like Bare, every session that the filter matches and that has the key in its model settings, without the filter limit or
// offset. For a key the store keeps an index of, the goal key among them, the query reads along that index, which the conditions are
// written to match, so the query never reads the sessions without the key.
func (s *store) Holding(ctx context.Context, f *sessionsv1.Filter, key string) ([]*sessionsv1.Session, error) {
	if !plainKey(key) {
		return nil, fmt.Errorf("%q is not a valid model settings key for finding sessions. Use only letters, digits and underscores.", key)
	}
	narrow := narrowing{where: []string{configKey("s", key) + " IS NOT NULL"}}
	// A key the store keeps an index of is read along that index, whose condition leaves out the sessions that ended for compression. A
	// listing without ids leaves out the sessions a continuation follows anyway, so only then does it take the index and its condition
	if len(f.GetIds()) == 0 && slices.Contains(keyedIndexes(s.indexedKeys()...), key) {
		narrow.where = append(narrow.where, "COALESCE(s.end_reason, '') <> 'compression'")
		narrow.index = keyIndexName(key)
	}
	list, _, err := s.list(ctx, unlimited(f), false, narrow)
	return list, err
}

// SubagentsOf lists, like Bare, every session that the filter matches and that runs as a subagent under one of the parents, without the
// filter limit or offset. The query reads along the parent session index, in every profile.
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

// plainKey reports whether the key has only letters, digits and underscores. Such a key goes verbatim into a JSON path in an SQL statement.
func plainKey(key string) bool {
	return key != "" && !strings.ContainsFunc(key, func(c rune) bool {
		return c != '_' && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9')
	})
}

// unlimited returns the filter without its limit and offset.
func unlimited(f *sessionsv1.Filter) *sessionsv1.Filter {
	if f.GetLimit() == 0 && f.GetOffset() == 0 {
		return f
	}
	whole := proto.Clone(f).(*sessionsv1.Filter)
	whole.Limit, whole.Offset = 0, 0
	return whole
}

// narrowing describes what a listing adds to its filter: extra conditions with their arguments, the index for reading the sessions, which
// one of those conditions matches, and an order that goes before the listing order, with its arguments. An empty index leaves the choice to
// the query planner, and an empty rank keeps the listing order.
type narrowing struct {
	where    []string
	args     []any
	index    string
	rank     string
	rankArgs []any
}

// list returns the sessions that the filter matches and the narrowing allows, with their previews when asked and their status when the
// filter asks for it, and reports whether more sessions follow the page. A filter for one profile reads along the profile sessions index
// in list order, so a page stops once it is full and only the sessions on the page are read for their previews. With Filter.KeepPins, a
// second read after the page adds every pinned session the filter matches past the archived rule that the page does not hold, the newest
// started first.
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

// missedPins reads the pinned sessions that the filter and the narrowing match past the archived rule and that the page does not hold:
// archived ones too, and hidden ones only where the filter shows hidden sessions, the newest started first, without a limit or an offset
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
	held := map[string]bool{}
	for _, session := range page {
		held[session.GetId()] = true
	}
	return slices.DeleteFunc(found, func(session *sessionsv1.Session) bool { return held[session.GetId()] }), nil
}

// listedColumns returns the columns a listing reads: the record, and the raw preview after it when previews is set
func listedColumns(previews bool) string {
	if previews {
		return columns + ", " + previewSQL("s")
	}
	return columns
}

// listRows runs a query of listedColumns and returns its sessions in order, each with its preview when previews is set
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

// chainTitles gives each listed continuation without a title the title of the nearest earlier session of its compression chain that
// has one, as the list shows a compressed conversation at its tip: a title that landed on an earlier segment, such as the title model's
// answer written to the session a compression ended while the model answered, still names the conversation. The title source stays the
// continuation's own (upstream session_list.project_compression_tips)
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

// statuses returns, for each non-empty id, the status of its last stored message of any visibility by sessions.TurnStatus, read in one
// statement that finds the greatest message id of each session and reads only that row. An id without messages, a session the store does
// not have included, reads sessions.StatusEmpty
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
	// The limit stops the read at the nth session, so a large store is never counted whole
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
	// A session with no source counts under the surface that an empty source names when a session is made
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

// byIDLimit is how many conversations ByID lists when the filter sets no limit
const byIDLimit = 20

func (s *store) ByID(ctx context.Context, text string, f *sessionsv1.Filter) ([]*sessionsv1.Session, error) {
	needle := strings.ToLower(strings.TrimSpace(text))
	if needle == "" || f.GetLimit() < 0 {
		return nil, nil
	}
	// The limit caps the list whole, so no pinned session is added past it
	ask := cloneFilter(f)
	ask.Limit, ask.Offset, ask.KeepPins = cmp.Or(ask.GetLimit(), byIDLimit), 0, false
	// A conversation matches through any of its sessions, and ranks by its best match: an equal id, then an id that starts with the text,
	// then one that contains it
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
