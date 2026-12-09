package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// operators are the words the search syntax reads as operators when they are written in capitals. The routes leave them out of the words
// they match, and the bigram query keeps them as they are
var operators = []string{"AND", "OR", "NOT"}

// scanSkipped are the words a scan of the stored rows passes over: the operators and NEAR, which the word index reads and a scan can't
var scanSkipped = []string{"AND", "OR", "NOT", "NEAR"}

// rankOrder orders the hits of an index by its own rank. Only a read in this order has its damage reports looked into, because SQLite
// sorts by rank in a statement of its own that cuts the code of what failed
const rankOrder = "ORDER BY rank"

// likeSnippet is the snippet of a scan: SnippetChars characters of the text, from SnippetLead characters before the first case sensitive
// occurrence of the word bound first, or from the start when the word does not occur
var likeSnippet = "substr(m.content, max(1, instr(m.content, ?) - " + strconv.Itoa(sessions.SnippetLead) + "), " +
	strconv.Itoa(sessions.SnippetChars) + ")"

// contextBatch is how many hits one read of their context covers
const contextBatch = 500

// multimodal is the text of a context row that carries media and no text, so a picture is not shown as an empty line
const multimodal = "[multimodal content]"

// page is the limit and the offset that a search applies after ordering. A limit of -1 keeps every hit
type page struct {
	limit, offset int
}

// operator reports whether a word of a query is an operator of any case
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

// unspaced returns text without the whitespace at its ends, whitespace read the way upstream strips a word: a Unicode space or one of the
// four ASCII separators from 0x1c to 0x1f, which sessions.QueryWords splits words at too
func unspaced(text string) string {
	return strings.TrimFunc(text, func(r rune) bool { return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f })
}

// Words of a query other than its operators
func terms(query string) []string {
	var out []string
	for _, word := range sessions.QueryWords(query) {
		if !operator(word) {
			out = append(out, word)
		}
	}
	return out
}

// Each word but the operators quoted, so the index takes its characters literally
func quoteTerms(query string) string {
	words := sessions.QueryWords(query)
	for i, word := range words {
		if !operator(word) {
			words[i] = `"` + strings.ReplaceAll(word, `"`, `""`) + `"`
		}
	}
	return strings.Join(words, " ")
}

// Whether every word gives the trigram index three characters to match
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

// pairedWords reports whether every word of the query but its operators is a run of two letters or more that the bigram index pairs, its
// quotes and stars aside. The pairs of such a word match exactly where the word stands in a run, as a part of a word matches, while a word
// with other characters matches its Latin part as a whole token without its accents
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

// superseded returns the SQL condition of an original under the alias that left the transcript while a copy of it stays: a row taken back
// whose uid has a live or folded row in its session that holds other text, such as the cut tool result that a compaction keeps in its place
func superseded(alias string) string {
	return "(" + alias + ".active = 0 AND " + alias + ".compacted = 0 AND EXISTS (SELECT 1 FROM messages twin WHERE twin.session_id = " + alias +
		".session_id AND twin.message_uid = " + alias + ".message_uid AND twin.id <> " + alias + ".id AND (twin.active = 1 OR twin.compacted = 1) " +
		"AND twin.content IS NOT " + alias + ".content))"
}

// inList adds the condition that the column holds one of the values, and a condition no row meets when there are none
func inList(where []string, args []any, column string, values []string) ([]string, []any) {
	if len(values) == 0 {
		return append(where, "0"), args
	}
	return append(where, column+" IN ("+marks(len(values))+")"), append(args, strings2any(values)...)
}

// Shared conditions of a search over messages m and sessions s. Compacted_in keeps the rows of that session that left its live transcript,
// in place of the filter of taken back rows that include_inactive lifts. A row hidden from the person and a row only the model reads, such
// as the short text a prune leaves for the model in place of a long result, never match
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
	}
	return where, args
}

// searchTail are the columns every route reads after the snippet: the time and tool name of the row, the source, model, start and title of
// its session, and whether the row is a superseded original
var searchTail = "m.timestamp, COALESCE(m.tool_name, ''), s.source, COALESCE(s.model, ''), s.started_at, COALESCE(s.title, ''), " + superseded("m")

// searchOrder returns the order of the word, substring and pair routes for the sort the request asks for
func searchOrder(r *sessionsv1.SearchRequest) string {
	switch strings.ToLower(unspaced(r.GetSort())) {
	case sessions.SearchNewest:
		return "ORDER BY m.timestamp DESC, rank"
	case sessions.SearchOldest:
		return "ORDER BY m.timestamp ASC, rank"
	}
	return rankOrder
}

// Search finds the messages that match the query, as the sessions.Searching contract says. The fields the request names are checked before
// anything is read. The log names a slow search with the route it took, timing the search itself, and beside it the wait for a search
// permit, so a quick search that queued behind long ones is not taken for a slow one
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

// search returns the matches of the query, the route it took, and how long it waited for a search permit. A search holds one of the
// permits of the database file while it runs, so long searches never hold more than half of the readers. It reads one view of the
// database for the hits and their context, so a backfill that moves on meanwhile never hides a message from both the index and the scan
// of what the index has yet to reach, and a view a write cut into is searched again once. A ranked read whose report of damage the probe
// could not look into for disk errors fails with that report, as a damaged file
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

// route returns the matches of the sanitized query by the route it takes over the view the querier reads, and the route. A tool role
// filter scans the stored rows, because the word index holds only the start of a long tool result, and so does a store whose indexes are
// set aside after damage, which another process may have done
func (s *store) route(ctx context.Context, db querier, query string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, string, error) {
	if slices.Contains(r.GetRoles(), "tool") {
		hits, err := s.scanAll(ctx, db, query, p, r)
		return hits, "like_scan", err
	}
	if s.isStale(ctx, db) {
		hits, err := s.staleScan(ctx, db, query, p, r)
		return hits, "like_scan_fts_stale", err
	}
	// The trigram and bigram indexes serve while their backfills fill too, and the messages a backfill has yet to reach are scanned for
	// beside them (unreached), so a part of a word stays findable during upkeep
	trigram, bigram, order := s.trigram.Load(), s.bigram.Load(), searchOrder(r)
	if hasCJK(query) {
		return s.cjkRoute(ctx, db, query, order, trigram, bigram, p, r)
	}
	return s.latinRoute(ctx, db, query, order, trigram, bigram, p, r)
}

// cjkRoute returns the matches of a query with Chinese, Japanese or Korean text, stars dropped and outer quotes let go. When every CJK word
// has three CJK characters or more and no filter reaches rows the trigram index leaves out, the words match as parts of words combined by
// the operators. Else a query whose words are all runs of two letters or more that the bigram index pairs matches their pairs combined by
// the operators, when that finds anything. Any other query matches when any one of its words appears in the stored text, newest first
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
	// The bigram index holds no tool output, so with no hits the scan after it looks at tool output too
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
		// A route above found the indexes damaged and set them aside, so the search answers as every later one on this store does
		hits, err = s.staleScan(ctx, db, query, p, r)
		return hits, "like_scan_fts_stale", err
	}
	return hits, "like_scan", err
}

// latinRoute returns the matches of a query without CJK text from the word index, with the messages a rebuild has yet to reach scanned
// for. A query that finds nothing is tried again with each word of three characters or more as a part of a word, then over the bigram
// index, where a word written against Chinese, Japanese or Korean letters is a token of its own, and then with its units joined by OR
// as sessions.AnyTerm gives it. Each retry keeps the filters, the order, the limit and the offset. A query the word index refuses matches
// nothing, with no retry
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
		// A retry found the indexes damaged and set them aside, so the search answers as every later one on this store does
		hits, err := s.staleScan(ctx, db, query, p, r)
		return hits, "like_scan_fts_stale", err
	}
	return hits, route, nil
}

// withGap adds to the hits of an index the matches among the messages a rebuild of the word index has yet to reach, so no match goes
// missing while it fills, each message once and up to the limit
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

// staleScan returns the matches of a scan of the stored rows while the indexes are set aside: the query with its operators, and on a miss
// of text without CJK the query with its units joined by OR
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
	return slices.Contains(trigramExcluded, source)
}

// unindexedSources reports whether the request keeps to a source whose sessions the trigram index leaves out, which only a scan reaches
func unindexedSources(r *sessionsv1.SearchRequest) bool {
	return slices.ContainsFunc(r.GetSources(), excludedSource) || slices.ContainsFunc(r.GetSourceScope().GetNames(), excludedSource)
}

// Whether a CJK word of the query is too short for the trigram index, which then can't serve it
func shortCJK(query string) bool {
	for _, word := range terms(query) {
		if hasCJK(word) && countCJK(word) < 3 {
			return true
		}
	}
	return false
}

// dropStars returns the query without the stars that end its words, because the CJK routes match no prefix. A word of stars alone stays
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

// Matches of one index, false when the query can't run against it
func (s *store) match(ctx context.Context, db querier, table, query, order string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, bool,
	error) {
	return s.matchSaying(ctx, db, table, fmt.Sprintf("snippet(%s, -1, '>>>', '<<<', '...', 40)", table), nil, query, order, p, r)
}

// Matches of the bigram index, false when the query can't run against it. The index holds the pairs of the words, so what each hit says
// is read from the message around the first word of the query, as a scan says it
func (s *store) pairs(ctx context.Context, db querier, query, order string, p page, r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, bool, error) {
	words := terms(query)
	if len(words) == 0 {
		return nil, false, nil
	}
	return s.matchSaying(ctx, db, bigramIndex.table, likeSnippet, []any{words[0]}, bigramQuery(query), order, p, r)
}

// matchSaying returns the matches of one index, each saying what the expression of the message makes of it, the arguments of that
// expression given first. It reports false when the index can't serve the query: SQLite refused the query, or the index is damaged, which
// sets the indexes aside so the route answers from the stored rows. A ranked read that SQLite failed with its bare code for damage is
// looked into first, and damage the index does not show as its own fails closed
func (s *store) matchSaying(ctx context.Context, db querier, table, saying string, lead []any, query, order string, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, bool, error) {
	where, args := searchWhere([]string{table + " MATCH ?"}, []any{query}, r)
	hits, err := hitsOf(ctx, db, fmt.Sprintf(`SELECT m.id, m.session_id, m.role, %s, %s
		FROM %s JOIN messages m ON m.id = %s.rowid JOIN sessions s ON s.id = m.session_id%s %s LIMIT ? OFFSET ?`, saying, searchTail, table, table,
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
		// The detach logs the damage. Indexes another search set aside already serve as set aside, and a detach that failed fails closed
		if detach := s.detach(ctx, err); detach != nil && !s.stale.Load() {
			return nil, false, detach
		}
		return nil, false, nil
	case unrunnable(err):
		log.Debug().Str("index", table).Err(err).Msg("The search index could not run the query")
		return nil, false, nil
	}
	return nil, false, err
}

// unrunnable reports whether SQLite refused to run a statement, such as a query the index syntax rejects or an index the file lacks, which
// leaves the file as it was
func unrunnable(err error) bool {
	c, ok := code(err)
	return ok && c&0xff == 1
}

// rankProbe is the disk I/O error of the probe that looked into a ranked read's report of damage. It unwraps to the I/O error, so the view
// is read again, and keeps the report it looked into, which a search that runs out of tries gives instead
type rankProbe struct {
	err, failed error
}

func (p *rankProbe) Error() string { return p.err.Error() }

func (p *rankProbe) Unwrap() error { return p.err }

// rankDamage looks into the report of damage of a ranked read of the index. SQLite reports the failure of the sort by rank with the
// primary code alone, so damage the index reports as its own reads as damage to the whole file. The same view is asked again for the rank
// of every match without the sort, which keeps the full code. It returns that error when the index alone reports the damage, a *rankProbe
// when the probe met a disk I/O error, and failed otherwise, so damage the index does not show again fails closed
func rankDamage(ctx context.Context, db querier, table, query string, failed error) error {
	err := drain(ctx, db, "SELECT bm25("+table+") FROM "+table+" WHERE "+table+" MATCH ?", query)
	switch {
	case err == nil:
	case transientRead(err):
		return &rankProbe{err: err, failed: failed}
	case indexScoped(err):
		log.Warn().Str("index", table).AnErr("ranked", failed).Err(err).Msg("A ranked session search reported damage to the whole database, " +
			"and the index alone reports it as its own, so the index is damaged and the database is not")
		return err
	default:
		log.Debug().Str("index", table).Err(err).Msg("The probe of a damaged ranked session search failed another way, so the search keeps " +
			"the report of damage")
	}
	return failed
}

// drain runs a statement and reads every row it returns, for what the reads report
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

// hitsOf runs a search statement and reads its hits, so a failure while the rows are read counts as the statement's own
func hitsOf(ctx context.Context, db querier, text string, args ...any) ([]*sessionsv1.Hit, error) {
	rows, err := db.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, err
	}
	return scanHits(rows)
}

// Any of the text columns holding the term
const anyColumn = `(COALESCE(m.content, '') LIKE ? ESCAPE '\' OR COALESCE(m.tool_name, '') LIKE ? ESCAPE '\' OR COALESCE(m.tool_calls, '') LIKE ? ESCAPE '\')`

func likeArgs(term string) []any {
	pattern := "%" + escapeLike(term) + "%"
	return []any{pattern, pattern, pattern}
}

// Matches found by scanning the messages for the query's words as scanClause reads them. This is what search does while the indexes are set
// aside and for tool output, which the index holds only the start of, newest first unless the request asks for the oldest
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

// unreached adds to the hits of the trigram or bigram index the matches among the messages its backfill has yet to reach that the index
// will hold: no tool output, and for the trigram index no session of a source it leaves out. They are found by scanning the stored text for
// the query as scanClause reads it, newest first, so no match goes missing while the index fills, each message once and up to the limit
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

// scanClause compiles a query into the condition a scan of the stored rows matches it by: the words of one OR group must all appear, AND
// and NEAR are passed over, NOT leaves out the rows with the next word, and quotes and stars come off each word. A group of left out words
// alone is dropped. It returns the condition, its arguments and the first word that must appear, which a snippet starts around, and an
// empty condition when no word must appear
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

// Matches of a scan of the messages for the conditions, in the order given, the anchor being the word the snippet starts around. A scan in
// the order of time, when walk says it is, walks every message by time and stops once it found enough, as long as the sessions of the
// profile hold at least half of every message stored, so a common word is found among the newest at once. Else it reads the messages of
// the profile's sessions alone and sorts what matched
func (s *store) like(ctx context.Context, db querier, anchor string, where []string, args []any, order string, walk bool, p page,
	r *sessionsv1.SearchRequest) ([]*sessionsv1.Hit, error) {
	where, args = searchWhere(where, args, r)
	values := append(append([]any{anchor}, args...), p.limit, p.offset)
	query := func(from string, where []string) string {
		return `SELECT m.id, m.session_id, m.role, ` + likeSnippet + `, ` + searchTail + from + whereSQL(where) + ` ` + order + ` LIMIT ? OFFSET ?`
	}
	if walk && walksByTime(ctx, db, r.GetProfile()) {
		// A file whose index of times another version of icebath dropped is scanned the other way until it is made again
		hits, err := hitsOf(ctx, db, query(" FROM messages m INDEXED BY "+timeIndex+" CROSS JOIN sessions s", append([]string{"s.id = m.session_id"},
			where...)), values...)
		if err == nil || !strings.Contains(err.Error(), "no such index") {
			return hits, err
		}
	}
	return hitsOf(ctx, db, query(" FROM messages m JOIN sessions s ON s.id = m.session_id", where), values...)
}

// Whether the messages of the sessions of the profile, every profile for none, are at least half of those the store keeps, as the counts
// the sessions keep tell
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

// neighboursSQL reads the context of a batch of hits, the ids of the hits bound in place of %s: for each hit the row its session shows at
// the next lower place, the hit itself and the row shown at the next higher place, in that order. A place is the slot of a row, and the
// shown row of a place is the one the shown-row rule picks, so a row only the model reads is never a neighbour
var neighboursSQL = `WITH target AS (SELECT id, session_id, COALESCE(display_slot, id) AS slot FROM messages WHERE id IN (%s))
	SELECT t.id, m.role, COALESCE(m.content, ''), CASE WHEN COALESCE(m.content, '') = '' THEN m.payload END,
		CASE WHEN m.id = t.id THEN 0 WHEN COALESCE(m.display_slot, m.id) < t.slot THEN -1 ELSE 1 END AS side
	FROM target t JOIN messages m ON m.id IN (t.id,
		(SELECT p.id FROM messages p WHERE p.session_id = t.session_id AND COALESCE(p.display_slot, p.id) < t.slot AND ` + shownRow("p") + `
			ORDER BY COALESCE(p.display_slot, p.id) DESC, p.id DESC LIMIT 1),
		(SELECT n.id FROM messages n WHERE n.session_id = t.session_id AND COALESCE(n.display_slot, n.id) > t.slot AND ` + shownRow("n") + `
			ORDER BY COALESCE(n.display_slot, n.id), n.id LIMIT 1))
	ORDER BY t.id, side`

// withContext fills the context of each hit from the view the querier reads, contextBatch hits a read. A read that fails leaves the
// context of its hits empty, because the context is extra to the hits, and only an ended context fails the search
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
			log.Debug().Err(err).Int("hits", len(batch)).Msg("The context of session search hits could not be read, so they go without it")
			continue
		}
		for _, hit := range batch {
			hit.Context = contexts[hit.GetId()]
		}
	}
	return nil
}

// neighbours reads the context rows of the hits with the ids, by hit id
func neighbours(ctx context.Context, db querier, ids []any) (map[int64][]*sessionsv1.Neighbour, error) {
	rows, err := db.QueryContext(ctx, fmt.Sprintf(neighboursSQL, marks(len(ids))), ids...)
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

// neighbourText returns the text a context row shows: its content, and for a row without text the mark of media when the stored row
// carries pictures or files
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

// project returns the hits with only the fields the projection names, every field when it names none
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
