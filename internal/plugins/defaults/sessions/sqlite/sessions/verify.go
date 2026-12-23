package sessions

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// copiedStatuses lists copy outcomes tracked against source row counts.
var copiedStatuses = []string{"complete", "partial", "failed"}

// findings collects recovery verification errors, accepted warnings for partial rescues, and whether data loss occurred.
type findings struct {
	failed, warned []string
	loss           bool
}

// flag records a warning when accepted in partial mode, or an error otherwise.
func (f *findings) flag(accepted bool, text string) {
	if accepted {
		f.warned, f.loss = append(f.warned, text), true
		return
	}
	f.failed = append(f.failed, text)
}

// unrun records an error for a check that failed to execute.
func (f *findings) unrun(check string, err error) {
	f.flag(false, "Could not run "+check+" on new database: "+strs.Sentence(err.Error()))
}

// verify checks the rescued database at output and returns health status, detailed check results, and session/message counts.
// Accepted losses in partial mode become warnings with loss_detected set; unaccepted losses become errors.
// Healthy means zero errors; complete means healthy with zero loss. keys are indexed model settings keys.
func verify(ctx context.Context, output string, copies map[string]*copyReport, cleanup map[string]int64, partial bool, keys ...string) (bool,
	map[string]any, int64, int64) {
	f := &findings{failed: []string{}, warned: []string{}}
	checks := map[string]any{}
	counts := map[string]int64{}
	verdict := func() (bool, map[string]any, int64, int64) {
		healthy := len(f.failed) == 0
		checks["errors"], checks["warnings"], checks["loss_detected"] = f.failed, f.warned, f.loss
		checks["healthy"], checks["complete"] = healthy, healthy && !f.loss
		return healthy, checks, counts["sessions"], counts["messages"]
	}
	if err := registerFunctions(); err != nil {
		f.unrun("checks", err)
		return verdict()
	}
	opens, why := probe(ctx, output)
	checks["opens_cleanly"] = opens
	if !opens {
		f.flag(false, "New database failed health probe: "+strs.Sentence(why))
	}
	uri, err := sqlitex.URI(output, "_pragma=busy_timeout(5000)")
	if err != nil {
		f.unrun("checks", err)
		return verdict()
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		f.unrun("checks", err)
		return verdict()
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	var names []string
	if err == nil {
		names, err = collect(rows)
	}
	if err != nil {
		f.unrun("table scan", err)
		return verdict()
	}
	tables := map[string]bool{}
	for _, name := range names {
		tables[name] = true
	}
	verifyStructure(ctx, db, checks, f, keys...)
	counts = verifyCounts(ctx, db, tables, copies, cleanup, partial, checks, f)
	verifySearch(ctx, db, tables, checks, f)
	return verdict()
}

// verifyStructure verifies integrity_check, foreign keys, journal mode, schema conformance, and cleared recovery markers.
func verifyStructure(ctx context.Context, db *sql.DB, checks map[string]any, f *findings, keys ...string) {
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	var integrity []string
	if err == nil {
		integrity, err = collect(rows)
	}
	if err != nil {
		f.unrun("integrity check", err)
	} else {
		checks["integrity_check"] = integrity
		if len(integrity) != 1 || integrity[0] != "ok" {
			said := strings.Join(integrity[:min(3, len(integrity))], "; ")
			if said == "" {
				said = "no output"
			}
			f.flag(false, "New database integrity check did not return ok: "+strs.Sentence(said))
		}
	}
	violations, err := foreignKeyRows(ctx, db)
	if err != nil {
		f.unrun("foreign key check", err)
	} else {
		checks["foreign_key_check"] = violations
		if len(violations) > 0 {
			f.flag(false, fmt.Sprintf("Foreign key check found %s referencing missing rows.", strs.Count(len(violations), "row")))
		}
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		f.unrun("journal mode query", err)
	}
	checks["journal_mode"] = mode
	reasons, err := layoutDrift(ctx, db, keys...)
	if err != nil {
		f.unrun("layout check", err)
	} else {
		checks["layout"] = reasons
		if len(reasons) > 0 {
			f.flag(false, "New database schema does not match the current version of icebath: "+strings.Join(reasons, ", ")+".")
		}
	}
	rows, err = db.QueryContext(ctx, `SELECT key FROM state_meta WHERE `+remadeKeys+` ORDER BY key`)
	var pending []string
	if err == nil {
		pending, err = collect(rows)
	}
	if err != nil {
		f.unrun("file marker check", err)
		return
	}
	checks["pending_keys"] = append([]string{}, pending...)
	if len(pending) > 0 {
		f.flag(false, "Damaged file markers and stale search index flags remained in the new database: "+strings.Join(pending, ", ")+".")
	}
}

// foreignKeyRows returns foreign key violations as [table, rowid, parent, key].
func foreignKeyRows(ctx context.Context, q querier) ([][]any, error) {
	rows, err := q.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := [][]any{}
	for rows.Next() {
		var table, parent string
		var rowid sql.NullInt64
		var key int64
		if err := rows.Scan(&table, &rowid, &parent, &key); err != nil {
			return nil, err
		}
		var at any
		if rowid.Valid {
			at = rowid.Int64
		}
		out = append(out, []any{table, at, parent, key})
	}
	return out, rows.Err()
}

// layoutDrift returns schema differences between the database and the declared schema for this version of icebath.
// Empty slice means full schema match. keys are indexed model settings keys.
func layoutDrift(ctx context.Context, q querier, keys ...string) ([]string, error) {
	want, err := declare(ctx, keys...)
	if err != nil {
		return nil, err
	}
	plan, err := sqlitex.Inspect(ctx, q, want)
	if mismatch, other := errors.AsType[*sqlitex.Mismatch](err); other {
		return mismatch.Reasons, nil
	}
	if err != nil {
		return nil, err
	}
	reasons := []string{}
	for _, table := range plan.Missing {
		reasons = append(reasons, "missing table "+table)
	}
	for _, column := range plan.Added {
		reasons = append(reasons, "missing column "+column)
	}
	for _, o := range plan.Dropped {
		kind := o.Type
		if kind == sqlitex.Virtual {
			kind = "virtual table"
		}
		reasons = append(reasons, kind+" "+o.Name+" differs")
	}
	return reasons, nil
}

// verifyCounts checks table row counts against source counts adjusted for excluded and cleaned rows, and flags
// partial/failed copies, dropped references, and reconstructed stand-in sessions. Failed session/message copies are
// fatal even in partial mode unless every session row is a stand-in preserving all messages.
func verifyCounts(ctx context.Context, db *sql.DB, tables map[string]bool, copies map[string]*copyReport, cleanup map[string]int64,
	partial bool, checks map[string]any, f *findings) map[string]int64 {
	names := []string{"sessions", "messages"}
	for table := range copies {
		if !slices.Contains(names, table) {
			names = append(names, table)
		}
	}
	slices.Sort(names)
	counts := map[string]int64{}
	for _, table := range names {
		if !tables[table] {
			continue
		}
		var n int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+sqlitex.Quote(table)).Scan(&n); err != nil {
			f.unrun("row count for "+table, err)
			continue
		}
		counts[table] = n
	}
	checks["table_counts"] = counts
	copied := slices.Sorted(maps.Keys(copies))
	for _, table := range copied {
		c := copies[table]
		// state_meta accumulates new entries during rescue, so its row count is not checked against the source table.
		if c == nil || c.Uncounted || table == "state_meta" || !slices.Contains(copiedStatuses, c.Status) {
			continue
		}
		want := c.SourceRows - c.Excluded - cleanup[table+"_removed"]
		if table == "sessions" {
			want += cleanup["sessions_reconstructed"]
		}
		if have, counted := counts[table]; counted && have != want {
			f.flag(partial, fmt.Sprintf("Table %s has %s in the new database (%s expected).", table, strs.Count(int(have), "row"),
				strs.Number(float64(want))))
		}
	}
	rebuilt, retained := cleanup["sessions_reconstructed"], cleanup["messages_retained"]
	// When every recovered session is a stand-in preserving all messages, only session metadata is lost.
	rebuiltAll := rebuilt > 0 && counts["sessions"] == rebuilt && counts["messages"] == retained && cleanup["messages_removed"] == 0
	for _, table := range copied {
		c := copies[table]
		if c == nil {
			continue
		}
		switch c.Status {
		case "partial":
			f.flag(partial, "Copy of "+table+" is partial.")
		case "failed":
			core := table == "sessions" || table == "messages"
			f.flag(partial && (!core || table == "sessions" && rebuiltAll), "Copy of "+table+" failed.")
		}
	}
	if n := cleanup["total_removed_or_relinked"]; n > 0 {
		f.flag(true, fmt.Sprintf("Removed or cleared %s to missing rows.", strs.Count(int(n), "reference")))
	}
	if rebuilt > 0 {
		f.flag(true, fmt.Sprintf("Reconstructed %s as stand-in sessions to preserve %s. Titles, models, timestamps, and costs for those sessions are lost.",
			strs.Count(int(rebuilt), "session"), strs.Count(int(retained), "message")))
	}
	return counts
}

// were returns "was" for 1 and "were" otherwise.
func were(n int64) string {
	if n == 1 {
		return "was"
	}
	return "were"
}

// verifySearch runs FTS integrity-check and an empty MATCH query on each present search index.
func verifySearch(ctx context.Context, db *sql.DB, tables map[string]bool, checks map[string]any, f *findings) {
	searched := map[string]string{}
	for _, i := range []index{wordIndex, trigramIndex, bigramIndex} {
		if !tables[i.table] {
			continue
		}
		name := sqlitex.Quote(i.table)
		_, err := db.ExecContext(ctx, `INSERT INTO `+name+` (`+name+`) VALUES ('integrity-check')`)
		if err == nil {
			var one int
			if err = db.QueryRowContext(ctx, `SELECT 1 FROM `+name+` WHERE `+name+` MATCH '""' LIMIT 1`).Scan(&one); errors.Is(err, sql.ErrNoRows) {
				err = nil
			}
		}
		if err != nil {
			searched[i.table] = err.Error()
			f.flag(false, "Search index "+i.table+" failed integrity check: "+strs.Sentence(err.Error()))
			continue
		}
		searched[i.table] = "ok"
	}
	checks["fts_checks"] = searched
}

// plausibleFloor is September 2001 in Unix seconds, used as the lower bound for valid reconstructed timestamps.
const plausibleFloor = 1e9

// rebuiltWarning is emitted for any best-effort rescue rebuilt from raw pages.
const rebuiltWarning = "Best-effort rescue: damaged table schemas could not be read, so rows were reconstructed from raw pages and mapped by position. Verify all counts before using the new database."

// headerWarning is emitted when page 1 of the private source copy had to be zeroed before rebuilding from raw pages.
const headerWarning = "SQLite rejected the damaged database because the page-1 header was corrupt, so the header on the private copy was zeroed to read the remaining pages. Uncheckpointed WAL rows are absent from the new database."

// verifyBestEffort evaluates a best-effort raw-page rebuild at output. Best-effort rescues always mark loss_detected
// and incomplete, emit rebuiltWarning (and headerWarning if header_zeroed), and fail health if every timestamp column
// is implausible or any row matched no known schema history layout (unrecognized_layout_rows / unrecognized_layout_widths).
func verifyBestEffort(ctx context.Context, output string, notes map[string]any, checks map[string]any) bool {
	errs, _ := checks["errors"].([]string)
	warned, _ := checks["warnings"].([]string)
	f := &findings{failed: slices.Clone(errs), warned: append(slices.Clone(warned), rebuiltWarning), loss: true}
	if f.failed == nil {
		f.failed = []string{}
	}
	if notes["header_zeroed"] == true {
		f.warned = append(f.warned, headerWarning)
	}
	uri, err := sqlitex.URI(output, "mode=ro&_pragma=busy_timeout(5000)")
	var db *sql.DB
	if err == nil {
		db, err = sql.Open("sqlite", uri)
	}
	var found []string
	if err == nil {
		found, err = implausibleTimes(ctx, db)
		db.Close()
	}
	if err != nil {
		f.unrun("plausibility check", err)
	}
	f.failed = append(f.failed, found...)
	if guessed := guessedRows(notes["unrecognized_layout_rows"]); guessed > 0 {
		widths, _ := notes["unrecognized_layout_widths"].(map[string][]int)
		var shapes []string
		for _, kind := range slices.Sorted(maps.Keys(widths)) {
			sizes := slices.Clone(widths[kind])
			slices.Sort(sizes)
			told := make([]string, len(sizes))
			for i, size := range sizes {
				told[i] = strconv.Itoa(size)
			}
			shapes = append(shapes, kind+" rows with "+strings.Join(told, "/")+" fields")
		}
		which := ""
		if len(shapes) > 0 {
			which = " (" + strings.Join(shapes, ", ") + ")"
		}
		f.failed = append(f.failed, fmt.Sprintf("%s reconstructed from raw pages matched no known schema layout and had to be mapped by position%s, so columns may be shifted. Inspect those sessions before using them.",
			strs.Count(int(guessed), "row"), which))
	}
	healthy := len(f.failed) == 0
	checks["errors"], checks["warnings"], checks["loss_detected"], checks["healthy"], checks["complete"] = f.failed, f.warned, true, healthy, false
	return healthy
}

// guessedRows extracts unrecognized_layout_rows as int64, returning 0 if unset.
func guessedRows(note any) int64 {
	switch n := note.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

// implausibleTimes flags tables where every non-stand-in row has a timestamp that is NULL or before plausibleFloor,
// indicating shifted column mapping during raw-page reconstruction. Stand-in sessions derive timestamps from messages,
// and isolated corrupt timestamps in otherwise valid rows do not fail the check.
func implausibleTimes(ctx context.Context, q querier) ([]string, error) {
	var found []string
	for _, c := range []struct {
		table, column, kept string
		args                []any
	}{
		{"sessions", "started_at", "COALESCE(title, '') NOT LIKE ?", []any{strings.Replace(standInTitle, "%d", "%", 1)}},
		{"messages", "timestamp", "1", nil},
	} {
		var total, implausible int64
		query := `SELECT COUNT(*), COALESCE(SUM(` + c.column + ` IS NULL OR ` + c.column + ` < ?), 0) FROM ` + c.table + ` WHERE ` + c.kept
		if err := q.QueryRowContext(ctx, query, append([]any{plausibleFloor}, c.args...)...).Scan(&total, &implausible); err != nil {
			return nil, err
		}
		if total > 0 && implausible == total {
			found = append(found, fmt.Sprintf("%s.%s is implausible in all %s reconstructed from raw pages (empty or before September 2001), indicating mismatched column order in the damaged table.",
				c.table, c.column, strs.Count(int(total), "row")))
		}
	}
	return found, nil
}
