package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	surfaces "github.com/lotekrelay/icebath/v2/internal/surface"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// operators lists FTS5 boolean operator keywords recognized when uppercase.
var operators = []string{"AND", "OR", "NOT"}

// scanSkipped lists FTS5 keywords omitted from LIKE table scans.
var scanSkipped = []string{"AND", "OR", "NOT", "NEAR"}

// rankOrder sorts FTS5 hits by relevance rank; queries in this order run rankDamage probes on corruption errors.
const rankOrder = "ORDER BY rank"

// likeSnippet returns the expression extracting a SnippetChars window starting SnippetLead characters before the first match.
var likeSnippet = sync.OnceValue(func() string {
	return "substr(m.content, max(1, instr(m.content, ?) - " + strconv.Itoa(sessions.SnippetLead) + "), " +
		strconv.Itoa(sessions.SnippetChars) + ")"
})

// contextBatch limits how many hits are hydrated with neighbor context per query.
const contextBatch = 500

// multimodal is the placeholder text shown in search context for media-only messages.
const multimodal = "[multimodal content]"

// page specifies LIMIT and OFFSET for search results; a negative limit returns all matches.
type page struct {
	limit, offset int
}

// operator reports whether word is a case-insensitive FTS boolean operator.
func operator(word string) bool {
	return slices.Contains(operators, strings.ToUpper(word))
}

func hasCJK(text string) bool {
	return strings.ContainsFunc(text, sessions.IsCJK)
}

func countCJK(text string) int {
	n := 0
	for _, r := range text {
		if sessions.IsCJK(r) {
			n++
		}
	}
	return n
}

// unspaced trims whitespace and ASCII group/unit separators (0x1c..0x1f) matching QueryWords tokenization.
func unspaced(text string) string {
	return strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f })
}

// terms returns non-operator query tokens in order.
func terms(query string) []string {
	var out []string
	for _, word := range sessions.QueryWords(query) {
		if !operator(word) {
			out = append(out, word)
		}
	}
	return out
}

// quoteTerms wraps non-operator terms in double quotes for literal FTS5 matching.
func quoteTerms(query string) string {
	words := sessions.QueryWords(query)
	for i, word := range words {
		if !operator(word) {
			words[i] = `"` + strings.ReplaceAll(word, `"`, `""`) + `"`
		}
	}
	return strings.Join(words, " ")
}

// trigramWords reports whether every query term has at least three runes for trigram matching.
func trigramWords(query string) bool {
	words := terms(unspaced(strings.Trim(query, `"`)))
	if len(words) == 0 {
		return false
	}
	for _, word := range words {
		if utf8.RuneCountInString(word) < 3 {
			return false
		}
	}
	return true
}

// pairedWords reports whether every non-operator term has at least two bigram-indexable runes.
func pairedWords(query string) bool {
	words := terms(query)
	if len(words) == 0 {
		return false
	}
	for _, word := range words {
		word = strings.ReplaceAll(word, `"`, "")
		if utf8.RuneCountInString(word) < 2 || strings.ContainsFunc(word, func(r rune) bool { return !paired(r) }) {
			return false
		}
	}
	return true
}

// superseded matches inactive, uncompacted rows replaced by a live or compacted twin with different content.
func superseded(alias string) string {
	return "(" + alias + ".active = 0 AND " + alias + ".compacted = 0 AND EXISTS (SELECT 1 FROM messages twin WHERE twin.session_id = " + alias +
		".session_id AND twin.message_uid = " + alias + ".message_uid AND twin.id <> " + alias + ".id AND (twin.active = 1 OR twin.compacted = 1) " +
		"AND twin.content IS NOT " + alias + ".content))"
}

// inList appends an IN (...) filter for values, or an unsatisfiable predicate when values is empty.
func inList(where []string, args []any, column string, values []string) ([]string, []any) {
	if len(values) == 0 {
		return append(where, "0"), args
	}
	return append(where, column+" IN ("+marks(len(values))+")"), append(args, strings2any(values)...)
}

// searchWhere appends visibility, source, role, time-range, profile, and session filters over messages m and sessions s.
func searchWhere(where []string, args []any, r *sessionsv1.SearchRequest) ([]string, []any) {
	switch in := r.GetCompactedIn(); {
	case in != "":
		where = append(where, "m.session_id = ? AND (m.compacted = 1 OR "+superseded("m")+")")
		args = append(args, in)
	case !r.GetIncludeInactive():
		where = append(where, "(m.active = 1 OR m.compacted = 1)")
	}
	where = append(where, "COALESCE(m.display_kind, '') <> 'hidden'", "m.model_only = 0")
	if len(r.GetSources()) > 0 {
		where, args = inList(where, args, "s.source", r.GetSources())
	}
	if len(r.GetExcludeSources()) > 0 {
		where = append(where, "s.source NOT IN ("+marks(len(r.GetExcludeSources()))+")")
		args = append(args, strings2any(r.GetExcludeSources())...)
	}
	if scope := r.GetSourceScope(); scope != nil {
		where, args = inList(where, args, "s.source", scope.GetNames())
	}
	if len(r.GetRoles()) > 0 {
		where, args = inList(where, args, "m.role", r.GetRoles())
	}
	if r.GetAfter() != nil {
		where = append(where, "s.started_at >= ?")
		args = append(args, seconds(r.GetAfter().AsTime()))
	}
	if r.GetBefore() != nil {
		where = append(where, "s.started_at < ?")
		args = append(args, seconds(r.GetBefore().AsTime()))
	}
	if r.GetProfile() != "" {
		where = append(where, "s.profile = ?")
		args = append(args, r.GetProfile())
	}
	if scope := r.GetSessions(); scope != nil {
		where, args = inList(where, args, "m.session_id", scope.GetIds())
	} else if r.GetCompactedIn() == "" {
		// Broad searches without explicit session IDs exclude hidden sessions (such as background transcripts).
		// Hidden sessions are only matched when targeted explicitly.
		where = append(where, "s.hidden = 0")
	}
	return where, args
}

// searchTail returns the result columns appended after the snippet in every search query.
var searchTail = sync.OnceValue(func() string {
	return "m.timestamp, COALESCE(m.tool_name, ''), s.source, COALESCE(s.model, ''), s.started_at, COALESCE(s.title, ''), " + superseded("m")
})

// searchOrder returns the SQL ORDER BY clause for the requested sort mode.
func searchOrder(r *sessionsv1.SearchRequest) string {
	switch strings.ToLower(unspaced(r.GetSort())) {
	case sessions.SearchNewest:
		return "ORDER BY m.timestamp DESC, rank"
	case sessions.SearchOldest:
		return "ORDER BY m.timestamp ASC, rank"
	}
	return rankOrder
}

// Search validates field projections, executes the search query, logs slow queries excluding admission wait, and projects results.
func (s *store) Search(ctx context.Context, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	fields, err := sessions.SearchProjection(r.GetFields())
	if err != nil {
		return nil, err
	}
	started := time.Now()
	hits, path, waited, err := s.search(ctx, r)
	if elapsed := time.Since(started) - waited; elapsed >= s.config.GetDuration(sqliteconfig.SearchSlowMS) {
		count := "err"
		if err == nil {
			count = fmt.Sprint(len(hits))
		}
		log.Info().Msgf("slow session search: path=%s elapsed=%.0fms admission_wait=%.0fms rows=%s query=%q", path,
			float64(elapsed)/float64(time.Millisecond), float64(waited)/float64(time.Millisecond), count, strs.Head(r.GetQuery(), 200))
	}
	if err != nil {
		return nil, err
	}
	return project(hits, fields), nil
}

// search acquires a search permit and runs the query and optional context hydration within a single consistent snapshot.
func (s *store) search(ctx context.Context, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, string, time.Duration, error) {
	query := sessions.Sanitize(r.GetQuery())
	if query == "" {
		return nil, "empty", 0, nil
	}
	path, err := s.openPath(ctx)
	if err != nil {
		return nil, "", 0, err
	}
	admitted := time.Now()
	release, err := budgetOf(path).admit(ctx)
	waited := time.Since(admitted)
	if err != nil {
		return nil, "", waited, err
	}
	defer release()
	limit, offset := sessions.SearchPage(r)
	p, read := page{limit: limit, offset: offset}, sessions.SearchContext(r)
	var hits []*sessionsv1.Hit
	var route string
	for range 2 {
		held, err := s.snapshot(ctx, func(q querier) error {
			var err error
			if hits, route, err = s.route(ctx, q, query, p, r); err != nil || !read {
				return err
			}
			return withContext(ctx, q, hits)
		})
		if probe, ok := errors.AsType[*rankProbe](err); ok {
			return nil, route, waited, translate(path, probe.failed)
		}
		if err != nil {
			return nil, route, waited, err
		}
		if held {
			break
		}
	}
	return hits, route, waited, nil
}

// route selects the search backend (LIKE scan for tool roles or stale indexes, CJK routing, or Latin FTS5 routing).
func (s *store) route(ctx context.Context, db querier, query string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, string, error) {
	if slices.Contains(r.GetRoles(), "tool") {
		hits, err := s.scanAll(ctx, db, query, p, r)
		return hits, "like_scan", err
	}
	if s.isStale(ctx, db) {
		hits, err := s.staleScan(ctx, db, query, p, r)
		return hits, "like_scan_fts_stale", err
	}
	// Scan unreached backfill rows alongside trigram/bigram queries so substring matches remain available during reindexing.
	trigram, bigram, order := s.trigram.Load(), s.bigram.Load(), searchOrder(r)
	if hasCJK(query) {
		return s.cjkRoute(ctx, db, query, order, trigram, bigram, p, r)
	}
	return s.latinRoute(ctx, db, query, order, trigram, bigram, p, r)
}

// cjkRoute searches CJK queries via trigram, bigram, or fallback LIKE scan.
func (s *store) cjkRoute(ctx context.Context, db querier, query, order string, trigram, bigram bool, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, string, error) {
	raw := unspaced(strings.Trim(dropStars(query), `"`))
	if trigram && countCJK(raw) >= 3 && !shortCJK(raw) && !unindexedSources(r) {
		hits, ok, err := s.match(ctx, db, trigramIndex.table, quoteTerms(raw), order, p, r)
		if err != nil {
			return nil, "trigram", err
		}
		if ok {
			if hits, err = s.withGap(ctx, db, query, hits, p, r); err == nil {
				hits, err = s.unreached(ctx, db, trigramIndex, raw, hits, p, r)
			}
			return hits, "trigram", err
		}
	}
	// Bigram index excludes tool output; fall through to LIKE scan when no hits match so tool output is checked too.
	if bigram && !s.stale.Load() && pairedWords(raw) {
		hits, ok, err := s.pairs(ctx, db, raw, order, p, r)
		if err == nil && ok {
			hits, err = s.unreached(ctx, db, bigramIndex, raw, hits, p, r)
		}
		if err != nil {
			return nil, "bigram", err
		}
		if ok && len(hits) > 0 {
			hits, err = s.withGap(ctx, db, query, hits, p, r)
			return hits, "bigram", err
		}
	}
	words := terms(raw)
	if len(words) == 0 {
		words = []string{raw}
	}
	clauses := make([]string, len(words))
	var args []any
	for i, word := range words {
		clauses[i] = anyColumn
		args = append(args, likeArgs(word)...)
	}
	hits, err := s.like(ctx, db, words[0], []string{"(" + strings.Join(clauses, " OR ") + ")"}, args, "ORDER BY m.timestamp DESC, m.id DESC", true, p,
		r)
	if err == nil && len(hits) == 0 && s.stale.Load() {
		// An earlier route detached damaged indexes during this search; switch to stale LIKE scan.
		hits, err = s.staleScan(ctx, db, query, p, r)
		return hits, "like_scan_fts_stale", err
	}
	return hits, "like_scan", err
}

// latinRoute searches non-CJK queries using FTS5 word matching, falling back to trigram, bigram, OR-expanded FTS5, or stale scan.
func (s *store) latinRoute(ctx context.Context, db querier, query, order string, trigram, bigram bool, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, string, error) {
	hits, ok, err := s.match(ctx, db, wordIndex.table, query, order, p, r)
	if err != nil {
		return nil, "fts5", err
	}
	if !ok {
		if s.stale.Load() {
			hits, err := s.staleScan(ctx, db, query, p, r)
			return hits, "like_scan_fts_stale", err
		}
		return nil, "fts5", nil
	}
	if hits, err = s.withGap(ctx, db, query, hits, p, r); err != nil {
		return nil, "fts5", err
	}
	route := "fts5"
	if len(hits) == 0 && trigram && !s.stale.Load() && trigramWords(query) {
		words := unspaced(strings.Trim(query, `"`))
		more, ok, err := s.match(ctx, db, trigramIndex.table, quoteTerms(words), order, p, r)
		if err == nil && ok {
			more, err = s.unreached(ctx, db, trigramIndex, words, more, p, r)
		}
		if err != nil {
			return nil, "trigram", err
		}
		if ok && len(more) > 0 {
			hits, route = more, "trigram"
		}
	}
	if len(hits) == 0 && bigram && !s.stale.Load() {
		more, ok, err := s.pairs(ctx, db, dropStars(query), order, p, r)
		if err == nil && ok {
			more, err = s.unreached(ctx, db, bigramIndex, dropStars(query), more, p, r)
		}
		if err != nil {
			return nil, "bigram", err
		}
		if ok && len(more) > 0 {
			hits, route = more, "bigram"
		}
	}
	if len(hits) == 0 && !s.stale.Load() {
		if loose, ok := sessions.AnyTerm(r.GetQuery()); ok {
			more, ok, err := s.match(ctx, db, wordIndex.table, loose, order, p, r)
			if err != nil {
				return nil, "fts5_or", err
			}
			if ok && len(more) > 0 {
				hits, route = more, "fts5_or"
			}
		}
	}
	if len(hits) == 0 && s.stale.Load() {
		// A fallback route detected index corruption and detached the indexes; fall back to stale LIKE scan.
		hits, err := s.staleScan(ctx, db, query, p, r)
		return hits, "like_scan_fts_stale", err
	}
	return hits, route, nil
}

// withGap supplements index hits with LIKE matches from rows not yet reached by the word index backfill.
func (s *store) withGap(ctx context.Context, db querier, query string, hits []*sessionsv1.Hit, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	room := -1
	if p.limit >= 0 {
		if room = p.limit - len(hits); room <= 0 {
			return hits, nil
		}
	}
	more, err := s.gap(ctx, db, query, room, r)
	if err != nil {
		return nil, err
	}
	return merged(hits, more, p.limit), nil
}

// staleScan scans stored rows using LIKE when FTS indexes are detached, retrying non-CJK queries with OR-joined terms on miss.
func (s *store) staleScan(ctx context.Context, db querier, query string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	hits, err := s.scanAll(ctx, db, query, p, r)
	if err != nil || len(hits) > 0 || hasCJK(query) {
		return hits, err
	}
	loose, ok := sessions.AnyTerm(r.GetQuery())
	if !ok {
		return hits, nil
	}
	return s.scanAll(ctx, db, loose, p, r)
}

func excludedSource(source string) bool {
	return slices.Contains(surfaces.Unsearched(), source)
}

// unindexedSources reports whether the request explicitly targets sources excluded from the trigram index.
func unindexedSources(r *sessionsv1.SearchRequest) bool {
	return slices.ContainsFunc(r.GetSources(), excludedSource) || slices.ContainsFunc(r.GetSourceScope().GetNames(), excludedSource)
}

// shortCJK reports whether any CJK term in query has fewer than three CJK runes.
func shortCJK(query string) bool {
	for _, word := range terms(query) {
		if hasCJK(word) && countCJK(word) < 3 {
			return true
		}
	}
	return false
}

// dropStars strips trailing '*' wildcards from non-operator terms while leaving standalone "*" intact.
func dropStars(query string) string {
	if !strings.Contains(query, "*") {
		return query
	}
	words := sessions.QueryWords(query)
	for i, word := range words {
		if !operator(word) {
			if trimmed := strings.TrimRight(word, "*"); trimmed != "" {
				words[i] = trimmed
			}
		}
	}
	if joined := strings.Join(words, " "); joined != "" {
		return joined
	}
	return query
}

// match executes an FTS5 snippet query against table.
func (s *store) match(ctx context.Context, db querier, table, query, order string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, bool,
	error) {
	return s.matchSaying(ctx, db, table, fmt.Sprintf("snippet(%s, -1, '>>>', '<<<', '...', 40)", table), nil, query, order, p, r)
}

// pairs executes a bigram FTS5 query and extracts snippets around the first term using LIKE offsets.
func (s *store) pairs(ctx context.Context, db querier, query, order string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, bool, error) {
	words := terms(query)
	if len(words) == 0 {
		return nil, false, nil
	}
	return s.matchSaying(ctx, db, bigramIndex.table, likeSnippet(), []any{words[0]}, bigramQuery(query), order, p, r)
}

// matchSaying executes an FTS query with a custom snippet expression, handling index corruption by detaching indexes.
func (s *store) matchSaying(ctx context.Context, db querier, table, saying string, lead []any, query, order string, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, bool, error) {
	where, args := searchWhere([]string{table + " MATCH ?"}, []any{query}, r)
	hits, err := hitsOf(ctx, db, fmt.Sprintf(`SELECT m.id, m.session_id, m.role, %s, %s
		FROM %s JOIN messages m ON m.id = %s.rowid JOIN sessions s ON s.id = m.session_id%s %s LIMIT ? OFFSET ?`, saying, searchTail(), table, table,
		whereSQL(where), order), append(append(slices.Clone(lead), args...), p.limit, p.offset)...)
	if err == nil {
		return hits, true, nil
	}
	if c, ok := code(err); ok && c == codeCorrupt && order == rankOrder {
		err = rankDamage(ctx, db, table, query, err)
		if _, probing := errors.AsType[*rankProbe](err); probing {
			return nil, false, err
		}
	}
	switch {
	case indexScoped(err):
		// detach logs the corruption; continue with scan if indexes are now marked stale, otherwise fail closed.
		if detach := s.detach(ctx, err); detach != nil && !s.stale.Load() {
			return nil, false, detach
		}
		return nil, false, nil
	case unrunnable(err):
		log.Debug().Str("index", table).Err(err).Msg("Search index query failed")
		return nil, false, nil
	}
	return nil, false, err
}

// unrunnable reports whether SQLite rejected the statement at parse/compile time (primary code SQLITE_ERROR).
func unrunnable(err error) bool {
	c, ok := code(err)
	return ok && c&0xff == 1
}

// rankProbe wraps a transient I/O error encountered while probing whether a ranked-sort corruption error is index-scoped.
type rankProbe struct {
	err, failed error
}

func (p *rankProbe) Error() string { return p.err.Error() }

func (p *rankProbe) Unwrap() error { return p.err }

// rankDamage probes an unranked bm25 query to distinguish index-scoped corruption from database-wide corruption.
func rankDamage(ctx context.Context, db querier, table, query string, failed error) error {
	err := drain(ctx, db, "SELECT bm25("+table+") FROM "+table+" WHERE "+table+" MATCH ?", query)
	switch {
	case err == nil:
	case transientRead(err):
		return &rankProbe{err: err, failed: failed}
	case indexScoped(err):
		log.Warn().Str("index", table).AnErr("ranked", failed).Err(err).Msg("Ranked search reported database-wide corruption, but unranked probe isolated corruption to the search index")
		return err
	default:
		log.Debug().Str("index", table).Err(err).Msg("Probe of damaged ranked search failed with a different error; preserving original corruption error")
	}
	return failed
}

// drain executes a query and consumes all rows to surface row-iteration errors.
func drain(ctx context.Context, db querier, text string, args ...any) error {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// hitsOf runs a search query and scans all result rows.
func hitsOf(ctx context.Context, db querier, text string, args ...any) ([]*sessionsv1.Hit, error) {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	return scanHits(rows)
}

// anyColumn matches rows where content, tool_name, or tool_calls contains a LIKE pattern.
const anyColumn = `(COALESCE(m.content, '') LIKE ? ESCAPE '\' OR COALESCE(m.tool_name, '') LIKE ? ESCAPE '\' OR COALESCE(m.tool_calls, '') LIKE ? ESCAPE '\')`

func likeArgs(term string) []any {
	pattern := "%" + escapeLike(term) + "%"
	return []any{pattern, pattern, pattern}
}

// scanAll searches stored message rows via LIKE when indexes are unavailable or tool rows are queried.
func (s *store) scanAll(ctx context.Context, db querier, query string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	clause, args, anchor := scanClause(query)
	if clause == "" {
		return nil, nil
	}
	direction := "DESC"
	if strings.ToLower(unspaced(r.GetSort())) == sessions.SearchOldest {
		direction = "ASC"
	}
	return s.like(ctx, db, anchor, []string{clause}, args, "ORDER BY m.timestamp "+direction+", m.id "+direction, true, p, r)
}

// unreached supplements trigram or bigram index results with LIKE matches from non-tool rows not yet indexed by backfill.
func (s *store) unreached(ctx context.Context, db querier, i index, query string, hits []*sessionsv1.Hit, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	room := -1
	if p.limit >= 0 {
		if room = p.limit - len(hits); room <= 0 {
			return hits, nil
		}
	}
	indexed, total, running, err := progressOf(ctx, db, i.prefix)
	if err != nil || !running {
		return hits, err
	}
	clause, args, anchor := scanClause(query)
	if clause == "" {
		return hits, nil
	}
	where := []string{"m.id > ? AND m.id <= ?", "m.role <> 'tool'", clause}
	if i == trigramIndex {
		where = append(where, trigramSessions("s"))
	}
	more, err := s.like(ctx, db, anchor, where, append([]any{reached(indexed, total), total}, args...), "ORDER BY m.timestamp DESC, m.id DESC",
		false, page{limit: room}, r)
	if err != nil {
		return nil, err
	}
	return merged(hits, more, p.limit), nil
}

// scanClause compiles query into a SQL LIKE boolean predicate, its bind arguments, and the first positive snippet anchor term.
func scanClause(query string) (string, []any, string) {
	type term struct {
		text    string
		negated bool
	}
	groups := [][]term{{}}
	negate := false
	for _, token := range sessions.QueryTokens(query) {
		switch strings.ToUpper(token) {
		case "OR":
			if len(groups[len(groups)-1]) > 0 {
				groups = append(groups, []term{})
			}
			negate = false
			continue
		case "AND", "NEAR":
			continue
		case "NOT":
			negate = true
			continue
		}
		if text := unspaced(strings.Trim(strings.Trim(token, `"`), "*")); text != "" {
			groups[len(groups)-1] = append(groups[len(groups)-1], term{text, negate})
			negate = false
		}
	}
	var compiled []string
	var args []any
	anchor := ""
	for _, group := range groups {
		if !slices.ContainsFunc(group, func(t term) bool { return !t.negated }) {
			continue
		}
		var clauses []string
		for _, t := range group {
			clause := anyColumn
			if t.negated {
				clause = "NOT " + clause
			} else if anchor == "" {
				anchor = t.text
			}
			clauses = append(clauses, clause)
			args = append(args, likeArgs(t.text)...)
		}
		compiled = append(compiled, "("+strings.Join(clauses, " AND ")+")")
	}
	if len(compiled) == 0 {
		return "", nil, ""
	}
	return "(" + strings.Join(compiled, " OR ") + ")", args, anchor
}

// like scans message rows matching where using timeIndex when walk is true and the profile contains at least half of all stored messages.
func (s *store) like(ctx context.Context, db querier, anchor string, where []string, args []any, order string, walk bool, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	where, args = searchWhere(where, args, r)
	values := append(append([]any{anchor}, args...), p.limit, p.offset)
	query := func(from string, where []string) string {
		return `SELECT m.id, m.session_id, m.role, ` + likeSnippet() + `, ` + searchTail() + from + whereSQL(where) + ` ` + order + ` LIMIT ? OFFSET ?`
	}
	if walk && walksByTime(ctx, db, r.GetProfile()) {
		// Fall back to an unindexed join if another process temporarily dropped timeIndex during rebuild.
		hits, err := hitsOf(ctx, db, query(" FROM messages m INDEXED BY "+timeIndex+" CROSS JOIN sessions s", append([]string{"s.id = m.session_id"},
			where...)), values...)
		if err == nil || !strings.Contains(err.Error(), "no such index") {
			return hits, err
		}
	}
	return hitsOf(ctx, db, query(" FROM messages m JOIN sessions s ON s.id = m.session_id", where), values...)
}

// walksByTime reports whether profile (or all profiles if empty) accounts for at least half of all stored messages.
func walksByTime(ctx context.Context, db querier, profile string) bool {
	if profile == "" {
		return true
	}
	var own, all int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(SUM(CASE WHEN profile = ? THEN stored_messages ELSE 0 END), 0), COALESCE(SUM(stored_messages), 0)
		FROM sessions`, profile).Scan(&own, &all); err != nil {
		return false
	}
	return own*2 >= all
}

func scanHits(rows *sql.Rows) ([]*sessionsv1.Hit, error) {
	defer rows.Close()
	var hits []*sessionsv1.Hit
	for rows.Next() {
		hit := &sessionsv1.Hit{}
		var roleText string
		var snippet sql.NullString
		var at, started float64
		var original int
		if err := rows.Scan(&hit.Id, &hit.SessionId, &roleText, &snippet, &at, &hit.ToolName, &hit.Source, &hit.Model, &started, &hit.Title,
			&original); err != nil {
			return nil, err
		}
		hit.Role, hit.Snippet, hit.Superseded = role(roleText), snippet.String, original != 0
		hit.Time, hit.SessionStarted = timestamppb.New(fromSeconds(at)), timestamppb.New(fromSeconds(started))
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// neighboursSQL returns the query fetching the previous visible slot, the hit itself, and the next visible slot for each hit ID in %s.
var neighboursSQL = sync.OnceValue(func() string {
	return `WITH target AS (SELECT id, session_id, COALESCE(display_slot, id) AS slot FROM messages WHERE id IN (%s))
	SELECT t.id, m.role, COALESCE(m.content, ''), CASE WHEN COALESCE(m.content, '') = '' THEN m.payload END,
		CASE WHEN m.id = t.id THEN 0 WHEN COALESCE(m.display_slot, m.id) < t.slot THEN -1 ELSE 1 END AS side
	FROM target t JOIN messages m ON m.id IN (t.id,
		(SELECT p.id FROM messages p WHERE p.session_id = t.session_id AND COALESCE(p.display_slot, p.id) < t.slot AND ` + shownRow("p") + `
			ORDER BY COALESCE(p.display_slot, p.id) DESC, p.id DESC LIMIT 1),
		(SELECT n.id FROM messages n WHERE n.session_id = t.session_id AND COALESCE(n.display_slot, n.id) > t.slot AND ` + shownRow("n") + `
			ORDER BY COALESCE(n.display_slot, n.id), n.id LIMIT 1))
	ORDER BY t.id, side`
})

// withContext populates Context on each hit in contextBatch chunks, ignoring non-fatal context load errors.
func withContext(ctx context.Context, db querier, hits []*sessionsv1.Hit) error {
	for start := 0; start < len(hits); start += contextBatch {
		batch := hits[start:min(start+contextBatch, len(hits))]
		ids := make([]any, len(batch))
		for i, hit := range batch {
			ids[i] = hit.GetId()
		}
		contexts, err := neighbours(ctx, db, ids)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Debug().Err(err).Int("hits", len(batch)).Msg("Failed to load context for session search hits; omitting context")
			continue
		}
		for _, hit := range batch {
			hit.Context = contexts[hit.GetId()]
		}
	}
	return nil
}

// neighbours queries neighboring visible messages keyed by hit ID.
func neighbours(ctx context.Context, db querier, ids []any) (map[int64][]*sessionsv1.Neighbour, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(neighboursSQL(), marks(len(ids))), ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]*sessionsv1.Neighbour{}
	for rows.Next() {
		var hit int64
		var roleText, content string
		var payload []byte
		var side int
		if err := rows.Scan(&hit, &roleText, &content, &payload, &side); err != nil {
			return nil, err
		}
		out[hit] = append(out[hit], sessions.Neighbour(role(roleText), neighbourText(content, payload)))
	}
	return out, rows.Err()
}

// neighbourText returns content, or multimodal when content is empty and payload contains media or attachments.
func neighbourText(content string, payload []byte) string {
	if content != "" || len(payload) == 0 {
		return content
	}
	var extra sessionsv1.Message
	if proto.Unmarshal(payload, &extra) != nil || len(extra.GetMedia()) == 0 && len(extra.GetAttachments()) == 0 {
		return ""
	}
	return multimodal
}

// project filters each hit to include only the fields requested in fields (or all fields if nil).
func project(hits []*sessionsv1.Hit, fields []string) []*sessionsv1.Hit {
	if fields == nil {
		return hits
	}
	for i, hit := range hits {
		kept := &sessionsv1.Hit{}
		for _, field := range fields {
			switch field {
			case "id":
				kept.Id = hit.GetId()
			case "session_id":
				kept.SessionId = hit.GetSessionId()
			case "role":
				kept.Role = hit.GetRole()
			case "snippet":
				kept.Snippet = hit.GetSnippet()
			case "time":
				kept.Time = hit.GetTime()
			case "tool_name":
				kept.ToolName = hit.GetToolName()
			case "source":
				kept.Source = hit.GetSource()
			case "model":
				kept.Model = hit.GetModel()
			case "session_started":
				kept.SessionStarted = hit.GetSessionStarted()
			case "title":
				kept.Title = hit.GetTitle()
			case "context":
				kept.Context = hit.GetContext()
			case "superseded":
				kept.Superseded = hit.GetSuperseded()
			}
		}
		hits[i] = kept
	}
	return hits
}
