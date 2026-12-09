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

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// copiedStatuses lists the copy statuses of a table that the damaged copy has, so the rescued table is held to the row count of the
// damaged table
var copiedStatuses = []string{"complete", "partial", "failed"}

// findings collects what the checks of a rescued database found: errors, which make the database unhealthy, warnings for the losses a
// partial rescue accepts, and whether anything was lost
type findings struct {
	failed, warned []string
	loss           bool
}

// flag records a loss: a warning when the rescue accepts it, and an error otherwise
func (f *findings) flag(accepted bool, text string) {
	if accepted {
		f.warned, f.loss = append(f.warned, text), true
		return
	}
	f.failed = append(f.failed, text)
}

// unrun records a check that could not run, which is an error
func (f *findings) unrun(check string, err error) {
	f.flag(false, "The "+check+" of the new database could not run: "+strs.Sentence(err.Error()))
}

// verify checks the rescued database at output, and returns whether it is healthy, the checks for the report, and its session and
// message counts. copies holds the copy result of each table, with the row count of the damaged table, and cleanup what finalize
// changed. A loss that a partial rescue accepts is a warning and sets loss_detected, and every other loss is an error. The database is
// healthy when no check found an error, and complete when it is healthy and lost nothing. keys are the model settings keys the store keeps
// an index of, which the rescued file has too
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
		f.flag(false, "The new database failed its health probe: "+strs.Sentence(why))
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
		f.unrun("read of the tables", err)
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

// verifyStructure checks that the rescued database is sound: its integrity check answers exactly ok, no row names a row that is not
// there, its layout is the one this version of icebath makes, and none of the markers that belong to the damaged file or its search
// indexes stayed. It also notes the journal mode. keys are the model settings keys the store keeps an index of, which the rescued file has
// too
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
				said = "nothing"
			}
			f.flag(false, "The integrity check of the new database did not answer ok, and it said: "+strs.Sentence(said))
		}
	}
	violations, err := foreignKeyRows(ctx, db)
	if err != nil {
		f.unrun("foreign key check", err)
	} else {
		checks["foreign_key_check"] = violations
		if len(violations) > 0 {
			f.flag(false, fmt.Sprintf("The foreign key check found %s naming a row that is not there.", strs.Count(len(violations), "row")))
		}
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		f.unrun("read of the journal mode", err)
	}
	checks["journal_mode"] = mode
	reasons, err := layoutDrift(ctx, db, keys...)
	if err != nil {
		f.unrun("layout check", err)
	} else {
		checks["layout"] = reasons
		if len(reasons) > 0 {
			f.flag(false, "The layout of the new database is not the one this version of icebath makes: "+strings.Join(reasons, ", ")+".")
		}
	}
	rows, err = db.QueryContext(ctx, `SELECT key FROM state_meta WHERE `+remadeKeys+` ORDER BY key`)
	var pending []string
	if err == nil {
		pending, err = collect(rows)
	}
	if err != nil {
		f.unrun("check of the file markers", err)
		return
	}
	checks["pending_keys"] = append([]string{}, pending...)
	if len(pending) > 0 {
		f.flag(false, "Markers of the damaged file and its search indexes stayed in the new database: "+strings.Join(pending, ", ")+".")
	}
}

// foreignKeyRows returns each row the foreign key check reports, as its table, its row id, the table it names and the number of the key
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

// layoutDrift returns why the database is not of the layout this version of icebath declares: each table or column it lacks, each
// index, trigger, view or virtual table that differs from the declared one or is not declared, or why it can't be made so in place.
// A database of the layout gets no reason. keys are the model settings keys the store keeps an index of, which the rescued file has too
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
		reasons = append(reasons, "the table "+table+" is missing")
	}
	for _, column := range plan.Added {
		reasons = append(reasons, "the column "+column+" is missing")
	}
	for _, o := range plan.Dropped {
		kind := o.Type
		if kind == sqlitex.Virtual {
			kind = "virtual table"
		}
		reasons = append(reasons, "the "+kind+" "+o.Name+" differs")
	}
	return reasons, nil
}

// verifyCounts counts the rows of the sessions, the messages and every table the rescue copied, and holds each copied table whose damaged
// rows were counted to that count, less the rows the copy left out for the new database to make again and the rows finalize removed,
// and with the stand-in sessions finalize made. It flags every loss the copies and finalize report: a copy that is partial or failed,
// links to lost rows that were removed or cleared, and sessions kept as stand-ins. A failed copy of the sessions or the messages is an
// error even when a partial rescue accepts losses, except for sessions whose every row is a stand-in that keeps every message. It
// returns the counts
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
			f.unrun("count of "+table, err)
			continue
		}
		counts[table] = n
	}
	checks["table_counts"] = counts
	copied := slices.Sorted(maps.Keys(copies))
	for _, table := range copied {
		c := copies[table]
		// The new database makes state_meta keys of its own beside the copied ones, so its count is not held to the damaged table
		if c == nil || c.Uncounted || table == "state_meta" || !slices.Contains(copiedStatuses, c.Status) {
			continue
		}
		want := c.SourceRows - c.Excluded - cleanup[table+"_removed"]
		if table == "sessions" {
			want += cleanup["sessions_reconstructed"]
		}
		if have, counted := counts[table]; counted && have != want {
			f.flag(partial, fmt.Sprintf("The table %s has %s in the new database, and %s %s expected.", table, strs.Count(int(have), "row"),
				strs.Number(float64(want)), were(want)))
		}
	}
	rebuilt, retained := cleanup["sessions_reconstructed"], cleanup["messages_retained"]
	// Sessions that are all stand-ins keep every message whose session row was lost: the messages are kept, and only the session details are
	// lost
	rebuiltAll := rebuilt > 0 && counts["sessions"] == rebuilt && counts["messages"] == retained && cleanup["messages_removed"] == 0
	for _, table := range copied {
		c := copies[table]
		if c == nil {
			continue
		}
		switch c.Status {
		case "partial":
			f.flag(partial, "The copy of "+table+" is partial.")
		case "failed":
			core := table == "sessions" || table == "messages"
			f.flag(partial && (!core || table == "sessions" && rebuiltAll), "The copy of "+table+" failed.")
		}
	}
	if n := cleanup["total_removed_or_relinked"]; n > 0 {
		f.flag(true, fmt.Sprintf("%s to rows the rescue lost %s removed or cleared.", strs.Count(int(n), "reference"), were(n)))
	}
	if rebuilt > 0 {
		f.flag(true, fmt.Sprintf("%s could not be rescued and %s reconstructed as stand-in sessions to keep %s. Their titles, models, times "+
			"and costs are lost.", strs.Count(int(rebuilt), "session"), were(rebuilt), strs.Count(int(retained), "message")))
	}
	return counts
}

// were is the verb that goes with the count
func were(n int64) string {
	if n == 1 {
		return "was"
	}
	return "were"
}

// verifySearch runs the integrity check of each search index the rescued database has, and a search for nothing that reads its stored
// data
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
			f.flag(false, "The search index "+i.table+" failed its integrity check: "+strs.Sentence(err.Error()))
			continue
		}
		searched[i.table] = "ok"
	}
	checks["fts_checks"] = searched
}

// plausibleFloor is the earliest session start or message time, in Unix seconds, that a database rebuilt from the raw pages may hold in
// every row and still be trusted: September 2001, before any session icebath stores
const plausibleFloor = 1e9

// rebuiltWarning is the warning that every rescue rebuilt from the raw pages carries
const rebuiltWarning = "This rescue is a best effort: the layout of the damaged tables could not be read, so the rows were rebuilt from " +
	"the raw pages and put in their columns by guess. Check every count before you use the new database."

// headerWarning is the warning for a rescue from the raw pages that cleared the damaged header of its private copy first
const headerWarning = "SQLite refused the damaged file as not a database, because the header of its first page is damaged, so the header " +
	"of the private copy was cleared to read the pages behind it. Rows written only to the write-ahead log after its last checkpoint are " +
	"not in the new database."

// verifyBestEffort brings the checks that verify made of a rescue rebuilt from the raw pages to their verdict, and returns whether the new
// database at output is healthy. notes are what the rebuild reported. Such a rescue can't tell what it lost, so it always reports a loss
// and is never complete, and it warns that its rows were placed by guess and, when notes say so, that the header of the private copy was
// cleared. The integrity, key and search checks pass on a rebuild that put the cells of every row in the wrong columns, because every row
// still goes in, so two more findings are errors: times that are implausible in every row, and rows that went in by position because their
// width matched no column order of the schema history, which notes count as unrecognized_layout_rows (an int64) and give by kind as the
// widths in unrecognized_layout_widths (a map[string][]int)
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
		f.failed = append(f.failed, fmt.Sprintf("%s rebuilt from the raw pages matched no column order of the schema history and went in by "+
			"position%s, so their fields may be shifted. Check those sessions before you use them.", strs.Count(int(guessed), "row"), which))
	}
	healthy := len(f.failed) == 0
	checks["errors"], checks["warnings"], checks["loss_detected"], checks["healthy"], checks["complete"] = f.failed, f.warned, true, healthy, false
	return healthy
}

// guessedRows returns the count of rows that a rebuild from the raw pages put in place by position, 0 when the note holds none
func guessedRows(note any) int64 {
	switch n := note.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

// implausibleTimes returns an error line for each of the session starts and the message times that are implausible in every row of the
// database: empty or before plausibleFloor. The rebuild of a table whose columns are in another order than the new database declares puts
// counters and text where these times belong, and the zero that fills an empty cell, so a time wrong in every row gives the mapping away.
// A stand-in session that finalize made starts at its earliest message, or at 0 when no message has a time, so stand-ins are left out of
// the sessions counted, and a few rows with a wrong time are what damage leaves and are no error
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
			found = append(found, fmt.Sprintf("%s.%s is implausible in all %s rebuilt from the raw pages, empty or before September 2001, so "+
				"the columns of the damaged table were in another order than the new database declares and the cells went into the wrong "+
				"columns.", c.table, c.column, strs.Count(int(total), "row")))
		}
	}
	return found, nil
}
