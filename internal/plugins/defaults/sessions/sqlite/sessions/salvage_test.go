package sessions

import (
	"bytes"
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
)

// quiet discards progress messages during copy tests.
func quiet(string, sessions.Tone) {}

// salvageSource creates a database with n messages sized so leaf pages hold a few rows each, then closes it cleanly.
func salvageSource(t *testing.T, n int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.db")
	db := declaredDB(t, "file:"+path)
	run := execer(t, db)
	run(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s1', 'default', 'cli', 1700000000)`)
	run(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?) INSERT INTO messages (session_id, role, content, timestamp,
		message_uid) SELECT 's1', 'user', printf('%0300d', i), 1700000000 + i, 'u' || i FROM n`, n)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// leafRange records a table leaf page number and its inclusive rowid range.
type leafRange struct{ page, first, last int64 }

// leafRanges returns the leaf pages of table in B-tree order for a table with contiguous 1-based rowids.
func leafRanges(t *testing.T, path, table string) []leafRange {
	t.Helper()
	db := openDB(t, "file:"+path+"?mode=ro")
	rows, err := db.QueryContext(t.Context(), `SELECT pageno, ncell FROM dbstat WHERE name = ? AND pagetype = 'leaf' ORDER BY path`, table)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []leafRange
	next := int64(1)
	for rows.Next() {
		var page, cells int64
		if err := rows.Scan(&page, &cells); err != nil {
			t.Fatal(err)
		}
		out = append(out, leafRange{page: page, first: next, last: next + cells - 1})
		next += cells
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

// smashPage overwrites a single database page at path to simulate localized page corruption.
func smashPage(t *testing.T, path string, page int64) {
	t.Helper()
	db := openDB(t, "file:"+path+"?mode=ro")
	var size int64
	if err := db.QueryRowContext(t.Context(), `PRAGMA page_size`).Scan(&size); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, int(size/4)), size*(page-1)); err != nil {
		t.Fatal(err)
	}
}

// copied runs copyTable on table into a fresh schema database and returns the report and destination handle.
func copied(t *testing.T, source, table string, partial bool, rule copyRule) (*copyReport, *sql.DB) {
	t.Helper()
	in := openDB(t, "file:"+source+"?mode=ro")
	out := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "out.db"))
	report, err := copyTable(t.Context(), in, out, table, 7, partial, rule, quiet)
	if err != nil {
		t.Fatal(err)
	}
	return report, out
}

// messageIDs returns all message IDs in db sorted ascending.
func messageIDs(t *testing.T, db *sql.DB) []int64 {
	t.Helper()
	var ids []int64
	for _, text := range firstColumn(t, db, `SELECT id FROM messages ORDER BY id`) {
		id, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// between returns the inclusive integer sequence from first to last.
func between(first, last int64) []int64 {
	var out []int64
	for id := first; id <= last; id++ {
		out = append(out, id)
	}
	return out
}

func TestSkippedRangesMergeWhenAdjacentWithOneReason(t *testing.T) {
	t.Parallel()
	var ranges []skipped
	ranges = appendSkipped(ranges, 5, 5, "damaged")
	ranges = appendSkipped(ranges, 6, 9, "damaged")
	ranges = appendSkipped(ranges, 10, 10, "refused")
	ranges = appendSkipped(ranges, 12, 12, "refused")
	ranges = appendSkipped(ranges, 11, 11, "limit")
	ranges = appendSkipped(ranges, 8, 10, "limit")
	ranges = appendSkipped(ranges, math.MaxInt64, math.MaxInt64, "refused")
	want := []skipped{{5, 9, "damaged"}, {10, 10, "refused"}, {12, 12, "refused"}, {8, 11, "limit"}, {math.MaxInt64, math.MaxInt64, "refused"}}
	if !slices.Equal(ranges, want) {
		t.Fatalf("ranges are %v, want %v", ranges, want)
	}
	if span := skippedSpan(want[:3]); span != 7 {
		t.Fatalf("span = %d, want 7", span)
	}
	if span := skippedSpan([]skipped{{math.MinInt64, math.MaxInt64, "all"}}); span != math.MaxUint64 {
		t.Fatalf("full int64 span = %d, want math.MaxUint64", span)
	}
	if half := rowidMiddle(math.MinInt64, math.MaxInt64); half != -1 {
		t.Fatalf("rowidMiddle(MinInt64, MaxInt64) = %d, want -1", half)
	}
	if half := rowidMiddle(4, 5); half != 4 {
		t.Fatalf("rowidMiddle(4, 5) = %d, want 4", half)
	}
}

func TestRowidBoundsOfIntactTables(t *testing.T) {
	t.Parallel()
	db := openDB(t, "file:"+scratch(t, `CREATE TABLE empty (a TEXT)`, `CREATE TABLE spread (a TEXT)`,
		`INSERT INTO spread (rowid, a) VALUES (-40, 'x'), (3, 'y'), (90000, 'z')`))
	empty := rowidBounds(t.Context(), db, "empty")
	if !empty.Empty || empty.Unavailable || len(empty.Errors) > 0 {
		t.Fatalf("empty bounds = %+v", empty)
	}
	spread := rowidBounds(t.Context(), db, "spread")
	if spread.Empty || spread.Low != -40 || spread.High != 90000 || len(spread.Fallback) > 0 || len(spread.Probes) > 0 {
		t.Fatalf("spread bounds = %+v", spread)
	}
	high := gallopEdge(t.Context(), db, "spread", true, -40)
	if !high.Capped || high.Bound <= 90000 || high.Bound >= 2*90000 || high.Probes == 0 || high.Probes > 64 {
		t.Fatalf("high gallop = %+v", high)
	}
	// Verify outward edge probing over rowids 1..100 in both directions.
	counted := openDB(t, "file:"+scratch(t, `CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 100) INSERT INTO t (id, v) SELECT i, 'value ' || i FROM n`))
	if up := gallopEdge(t.Context(), counted, "t", true, 1); !up.Capped || up.Bound < 100 || up.Bound >= 10000 || up.Probes > 64 {
		t.Fatalf("gallop up from 1 = %+v", up)
	}
	if down := gallopEdge(t.Context(), counted, "t", false, 100); !down.Capped || down.Bound > 1 || down.Probes > 64 {
		t.Fatalf("gallop down from 100 = %+v", down)
	}
	low := gallopEdge(t.Context(), db, "spread", false, 90000)
	if !low.Capped || low.Bound >= -40 || low.Probes > 64 {
		t.Fatalf("low gallop = %+v", low)
	}
	end := gallopEdge(t.Context(), db, "spread", true, math.MaxInt64-1)
	if end.Capped || end.Bound != math.MaxInt64 || end.Probes != 0 {
		t.Fatalf("max int64 gallop = %+v", end)
	}
}

func TestSalvageCopiesAroundADamagedLeaf(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 400)
	pages := leafRanges(t, source, "messages")
	if len(pages) < 5 {
		t.Fatalf("messages leaf page count = %d, want >= 5", len(pages))
	}
	hit := pages[len(pages)/2]
	smashPage(t, source, hit.page)
	report, out := copied(t, source, "messages", true, copyRule{})
	want := slices.Concat(between(1, hit.first-1), between(hit.last+1, 400))
	if got := messageIDs(t, out); !slices.Equal(got, want) {
		t.Fatalf("salvage copied %d messages, want %d outside damaged page", len(got), len(want))
	}
	if report.Status != "partial" || report.Mode != rangeSalvage || report.CopiedRows != int64(len(want)) {
		t.Fatalf("report = %+v", report)
	}
	if span := skippedSpan(report.Skipped); span != uint64(hit.last-hit.first+1) {
		t.Fatalf("skipped %v span = %d, want %d", report.Skipped, span, hit.last-hit.first+1)
	}
	for _, s := range report.Skipped {
		if s.Low < hit.first || s.High > hit.last {
			t.Fatalf("skipped range %v outside damaged page [%d, %d]", s, hit.first, hit.last)
		}
	}
	var wrong int
	if err := out.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE content <> printf('%0300d', id)`).Scan(&wrong); err != nil || wrong > 0 {
		t.Fatalf("%d copied messages differ from source (%v)", wrong, err)
	}
}

func TestSalvageBoundsAndCopiesPastADamagedLowEdge(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 300)
	pages := leafRanges(t, source, "messages")
	hit := pages[0]
	smashPage(t, source, hit.page)
	report, out := copied(t, source, "messages", true, copyRule{})
	if got := messageIDs(t, out); !slices.Equal(got, between(hit.last+1, 300)) {
		t.Fatalf("salvage copied %d messages, want %d after damaged first page", len(got), 300-hit.last)
	}
	b := report.Bounds
	if b == nil || b.Empty || b.Unavailable || b.High != 300 || len(b.Errors) == 0 || !strings.HasPrefix(b.Errors[0], "low rowid") {
		t.Fatalf("bounds = %+v", b)
	}
	// MIN/MAX rowid aggregates use the index rather than the damaged table leaf page, avoiding full-domain fallback.
	if !slices.Equal(b.Aggregate, []string{"low"}) || len(b.Fallback) > 0 || b.Low != 1 {
		t.Fatalf("low edge did not use aggregate: %+v", b)
	}
	if report.Status != "partial" || report.CopiedRows != 300-hit.last || report.QueryLimit || report.RangeQueries >= 200 {
		t.Fatalf("report = %+v", report)
	}
}

// Damaged last leaf pages fall back to MIN/MAX or domain bounds while preserving all rows streamed before the read error.
func TestSalvageKeepsTheLastRowBeforeADamagedHighEdge(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 300)
	pages := leafRanges(t, source, "messages")
	if len(pages) < 3 {
		t.Fatalf("messages leaf page count = %d, want >= 3", len(pages))
	}
	last := pages[len(pages)-1]
	smashPage(t, source, last.page)
	report, out := copied(t, source, "messages", true, copyRule{})
	if got := messageIDs(t, out); !slices.Equal(got, between(1, last.first-1)) {
		t.Fatalf("salvage copied %d messages, want %d before damaged last page", len(got), last.first-1)
	}
	b := report.Bounds
	if b == nil || !slices.ContainsFunc(b.Errors, func(e string) bool { return strings.HasPrefix(e, "high rowid") }) ||
		!slices.Contains(b.Aggregate, "high") && !slices.Contains(b.Fallback, "high") {
		t.Fatalf("bounds = %+v", b)
	}
	if report.Status != "partial" || report.CopiedRows != last.first-1 || len(report.Skipped) == 0 {
		t.Fatalf("report = %+v", report)
	}
}

func TestSalvageOfAnUndamagedTableIsComplete(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 50)
	for _, partial := range []bool{false, true} {
		report, out := copied(t, source, "messages", partial, copyRule{})
		if report.Status != "complete" || report.CopiedRows != 50 || report.SourceRows != 50 || len(report.Skipped) > 0 || report.Rejected > 0 {
			t.Fatalf("partial=%v: report = %+v", partial, report)
		}
		if got := messageIDs(t, out); !slices.Equal(got, between(1, 50)) {
			t.Fatalf("partial=%v: copied %v", partial, got)
		}
	}
}

func TestCopyExactReadsOneRowByItsRowID(t *testing.T) {
	t.Parallel()
	source := salvageSource(t, 20)
	in := openDB(t, "file:"+source+"?mode=ro")
	out := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "out.db"))
	report := &copyReport{}
	columns := firstColumn(t, in, `SELECT name FROM pragma_table_info('messages')`)
	c := newTableCopy(t.Context(), in, out, "messages", columns, 5, copyRule{}, report, quiet)
	if read, err := c.copyExact(7); err != nil || !read {
		t.Fatalf("copyExact(7) = %v, %v", read, err)
	}
	if read, err := c.copyExact(500); err != nil || !read {
		t.Fatalf("copyExact(500) = %v, %v", read, err)
	}
	if got := messageIDs(t, out); !slices.Equal(got, []int64{7}) || report.ExactRecovered != 1 || report.CopiedRows != 1 || report.RangeQueries != 2 {
		t.Fatalf("copied %v with report %+v", got, report)
	}
}

func TestRowsTheNewDatabaseRefusesAreSkippedAndCounted(t *testing.T) {
	t.Parallel()
	source := scratch(t,
		`CREATE TABLE session_notes (seq INTEGER PRIMARY KEY, session_id TEXT, after_id INTEGER, text TEXT, created_at REAL)`,
		`INSERT INTO session_notes VALUES (1, 's1', 0, 'one', 1), (2, 's1', 0, NULL, 2), (3, 's1', 0, 'three', 3)`,
		`CREATE TABLE message_reactions (seq, message_id INTEGER, session_id TEXT, author TEXT, emoji TEXT, at REAL, seen INTEGER)`,
		`INSERT INTO message_reactions VALUES (5, 1, 's1', 'me', 'x', 1, 0), ('not a number', 1, 's1', 'you', 'y', 1, 0)`)
	for _, partial := range []bool{false, true} {
		notes, out := copied(t, source, "session_notes", partial, copyRule{})
		if notes.Status != "partial" || notes.CopiedRows != 2 || notes.Rejected != 1 || len(notes.Skipped) != 1 || notes.Skipped[0].Low != 2 ||
			notes.Skipped[0].High != 2 {
			t.Fatalf("partial=%v: null-text note = %+v", partial, notes)
		}
		if got := firstColumn(t, out, `SELECT seq FROM session_notes ORDER BY seq`); !slices.Equal(got, []string{"1", "3"}) {
			t.Fatalf("partial=%v: copied notes = %v", partial, got)
		}
		reactions, _ := copied(t, source, "message_reactions", partial, copyRule{})
		if reactions.Status != "partial" || reactions.CopiedRows != 1 || reactions.Rejected != 1 || len(reactions.Skipped) != 1 ||
			!strings.Contains(reactions.Skipped[0].Error, "refused the row:") {
			t.Fatalf("partial=%v: mismatched-type reaction = %+v", partial, reactions)
		}
	}
}

func TestRoutingEntriesThatAreNotJSONAreRefusedAndCounted(t *testing.T) {
	t.Parallel()
	source := scratch(t,
		`CREATE TABLE gateway_routing (scope TEXT NOT NULL DEFAULT '', session_key TEXT NOT NULL, entry_json TEXT NOT NULL, updated_at REAL NOT NULL,
			PRIMARY KEY (scope, session_key))`,
		`INSERT INTO gateway_routing VALUES ('', 'a', '{"session_id": "s1"}', 1), ('', 'b', 'not json', 2), ('', 'c', '{session_id: "s2"}', 3)`)
	rule := copyRules(1)["gateway_routing"]
	for _, partial := range []bool{false, true} {
		report, out := copied(t, source, "gateway_routing", partial, rule)
		if report.Status != "partial" || report.CopiedRows != 2 || report.Rejected != 1 || len(report.Skipped) != 1 ||
			report.Skipped[0].Error != rule.Reason {
			t.Fatalf("partial=%v: report = %+v", partial, report)
		}
		if got := firstColumn(t, out, `SELECT session_key FROM gateway_routing ORDER BY session_key`); !slices.Equal(got, []string{"a", "c"}) {
			t.Fatalf("partial=%v: copied routes = %v", partial, got)
		}
	}
}

func TestStateMetaLeavesOutTheKeysTheNewDatabaseMakes(t *testing.T) {
	t.Parallel()
	source := scratch(t, `CREATE TABLE state_meta (key TEXT PRIMARY KEY, value TEXT)`,
		`INSERT INTO state_meta VALUES ('fts_stale', '1'), ('fts_rebuild_high_water', '9'), ('db_file_generation', 'g'),
			('sessions_list_revision', '41'), ('deferred-pick:s1', 'pick'), ('ftsx', 'kept'), ('prompt_refresh.epoch:s1', '3')`)
	rule := copyRules(1)["state_meta"]
	for _, partial := range []bool{false, true} {
		in := openDB(t, "file:"+source+"?mode=ro")
		out := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "out.db"))
		execer(t, out)(`INSERT INTO state_meta (key, value) VALUES ('deferred-pick:s1', 'older')`)
		report, err := copyTable(t.Context(), in, out, "state_meta", 2, partial, rule, quiet)
		if err != nil {
			t.Fatal(err)
		}
		if report.Status != "complete" || report.CopiedRows != 3 || report.Excluded != 4 || !slices.Equal(report.MadeKeys, rule.Made) {
			t.Fatalf("partial=%v: report = %+v", partial, report)
		}
		got := firstColumn(t, out, `SELECT key || '=' || value FROM state_meta WHERE key NOT LIKE 'sessions%' ORDER BY key`)
		if want := []string{"deferred-pick:s1=pick", "ftsx=kept", "prompt_refresh.epoch:s1=3"}; !slices.Equal(got, want) {
			t.Fatalf("partial=%v: keys = %v, want %v", partial, got, want)
		}
	}
	broken := scratch(t, `CREATE TABLE state_meta (name TEXT, data TEXT)`, `INSERT INTO state_meta VALUES ('a', 'b')`)
	report, _ := copied(t, broken, "state_meta", true, rule)
	if report.Status != "failed" || !strings.Contains(report.Error, "missing required column key") {
		t.Fatalf("missing key column report = %+v", report)
	}
	other := scratch(t, `CREATE TABLE gateway_hygiene_state (unrelated TEXT)`, `INSERT INTO gateway_hygiene_state VALUES ('a')`)
	report, _ = copied(t, other, "gateway_hygiene_state", false, copyRule{})
	if report.Status != "failed" || report.Error != "damaged and destination tables share no columns" {
		t.Fatalf("no shared column report = %+v", report)
	}
	report, _ = copied(t, other, "session_notes", false, copyRule{})
	if report.Status != "missing" {
		t.Fatalf("missing source table report = %+v", report)
	}
}

func TestCanonicalListsEveryTableOfTheSchema(t *testing.T) {
	t.Parallel()
	db := declaredDB(t, "file:"+filepath.Join(t.TempDir(), "schema.db"))
	for _, table := range firstColumn(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
		AND name NOT LIKE 'messages_fts%' ORDER BY name`) {
		if !slices.Contains(canonical, table) && !slices.Contains(runtimeTables, table) {
			t.Errorf("table %s missing from both canonical and runtimeTables", table)
		}
	}
	for _, table := range slices.Concat(canonical, runtimeTables) {
		if n := len(firstColumn(t, db, `SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table)); n != 1 {
			t.Errorf("recovery list includes %s, which schema does not create", table)
		}
	}
	if canonical[len(canonical)-1] != "state_meta" || slices.Index(canonical, "sessions") > slices.Index(canonical, "messages") ||
		slices.Index(canonical, "messages") > slices.Index(canonical, "message_reactions") ||
		slices.Index(canonical, "worker_executions") > slices.Index(canonical, "worker_receipts") {
		t.Fatalf("canonical tables out of dependency order: %v", canonical)
	}
}

func TestRescueRetiresEveryEpochSettlesItsWorkAndKeepsTheNumbers(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "source.db")
	db := declaredDB(t, "file:"+path)
	run := execer(t, db)
	run(`INSERT INTO sessions (id, profile, source, started_at) VALUES ('s1', 'default', 'cli', 1700000000)`)
	run(`INSERT INTO messages (id, session_id, role, content, timestamp, message_uid) VALUES (3, 's1', 'user', 'hi', 1700000001, 'u3')`)
	run(`INSERT INTO runtime_epochs (epoch, holder, instance, began_at, retired_at) VALUES (1, 'gone', 'a', 1, 100), (2, 'p2', 'b', 2, NULL),
		(3, 'p3', 'c', 3, NULL)`)
	run(`INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest, intent, status,
		owner_epoch, generation, created_at) VALUES ('started', 'r1', 'local:p2', 's1', '[]', '{}', 'd', 'queue', 'started', 2, 1, 1),
		('waiting', 'r2', 'local:p2', 's1', '[]', '{}', 'd', 'queue', 'queued', NULL, NULL, 2)`)
	run(`INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest) VALUES
		('admission-worker:started', 's1', 'compute', 2, 1, 'running', 'x'), ('admission-worker:started/child', 's1', 'child', 3, 1, 'registered', 'y'),
		('done', 's1', 'compute', 1, 1, 'terminal', 'z')`)
	run(`UPDATE sqlite_sequence SET seq = 9 WHERE name = 'runtime_epochs'`)
	run(`UPDATE sqlite_sequence SET seq = 50 WHERE name = 'messages'`)
	run(`INSERT INTO state_meta (key, value) VALUES ('sessions_list_revision', '41') ON CONFLICT(key) DO UPDATE SET value = '41'`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(t.TempDir(), "rescued.db")
	copies, ledger, err := (&store{}).copyCanonical(t.Context(), path, output, 1000, false, quiet)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"sessions", "messages", "runtime_epochs", "admissions", "worker_executions", "state_meta"} {
		if copies[table].Status != "complete" {
			t.Fatalf("%s copied as %+v", table, copies[table])
		}
	}
	if !slices.Equal(ledger.Retired, []int64{2, 3}) || !slices.Equal(ledger.Settled, []int64{2, 3}) || ledger.Sequences["runtime_epochs"] != 9 ||
		ledger.Sequences["messages"] != 50 || ledger.Error != "" {
		t.Fatalf("carried ledger = %+v", ledger)
	}
	out := openDB(t, "file:"+output)
	got := firstColumn(t, out, `SELECT epoch || ':' || COALESCE(retired_at, 'live') FROM runtime_epochs ORDER BY epoch`)
	if len(got) != 3 || got[0] != "1:100.0" || strings.HasSuffix(got[1], "live") || strings.HasSuffix(got[2], "live") {
		t.Fatalf("epochs = %v, want all retired and epoch 1 preserving original timestamp", got)
	}
	if got := firstColumn(t, out, `SELECT admission_id || ':' || status FROM admissions ORDER BY admission_id`); !slices.Equal(got,
		[]string{"started:unknown", "waiting:queued"}) {
		t.Fatalf("admissions = %v", got)
	}
	if got := firstColumn(t, out, `SELECT execution_id || ':' || status FROM worker_executions ORDER BY execution_id`); !slices.Equal(got,
		[]string{"admission-worker:started:unknown", "admission-worker:started/child:terminal", "done:terminal"}) {
		t.Fatalf("executions = %v", got)
	}
	run = execer(t, out)
	run(`INSERT INTO runtime_epochs (holder, instance, began_at) VALUES ('next', 'd', 4)`)
	run(`INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES ('s1', 'user', 'next', 1700000002, 'u4')`)
	if got := firstColumn(t, out, `SELECT MAX(epoch) FROM runtime_epochs UNION ALL SELECT MAX(id) FROM messages`); !slices.Equal(got,
		[]string{"10", "51"}) {
		t.Fatalf("next epoch and message IDs = %v, want [10 51]", got)
	}
	revision, err := strconv.Atoi(firstColumn(t, out, `SELECT value FROM state_meta WHERE key = 'sessions_list_revision'`)[0])
	if err != nil || revision <= 41 {
		t.Fatalf("list revision = %d (%v), want > 41", revision, err)
	}
}
