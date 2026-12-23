package document

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Budget limits for SQLite schema and preview row summaries.
const (
	sqlitePreviewRows = 5
	sqliteMaxTables   = 200
	sqliteMaxCols     = 100
	sqliteCellChars   = 80
)

// sqlite formats a Markdown overview of a SQLite database's tables, sample rows, indexes, views, and triggers.
func sqlite(ctx context.Context, data []byte, using Using) (string, error) {
	if !bytes.HasPrefix(data, []byte(sqliteMagic)) {
		return "", fail("not a SQLite database (magic bytes do not match)")
	}
	file, remove, err := temporary(using.Scratch, data, ".sqlite")
	if err != nil {
		return "", err
	}
	defer remove()
	// Cap per-value memory at the file size (with a floor) so untrusted tables can read all stored rows while rejecting generated
	// columns that expand a few bytes into huge values.
	most := max(len(data), sqliteLeastValue)
	conn, done, err := sqlitex.Untrusted(ctx, file, most)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fail("SQLite read failed: %s", err.Error())
	}
	defer done()
	out, err := sqliteOverview(ctx, conn, most)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fail("SQLite read failed: %s", err.Error())
	}
	return out, nil
}

func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

type sqliteObject struct{ kind, name, sql string }

// sqliteOverview formats a Markdown overview from conn, a hardened untrusted-database connection (sqlitex.Untrusted) with a per-value
// limit of most bytes. Each statement finishes before the next begins.
func sqliteOverview(ctx context.Context, conn *sql.Conn, most int) (string, error) {
	rows, err := conn.QueryContext(ctx, "SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY type DESC, name")
	if err != nil {
		return "", err
	}
	var tables, others []sqliteObject
	for rows.Next() {
		var o sqliteObject
		if err := rows.Scan(&o.kind, &o.name, &o.sql); err != nil {
			rows.Close()
			return "", err
		}
		if o.kind == "table" {
			tables = append(tables, o)
		} else {
			others = append(others, o)
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return "", err
	}
	out := []string{"# SQLite database", "", fmt.Sprintf("%s and %s (indexes, views and triggers)", strs.Count(len(tables), "table"),
		strs.Count(len(others), "other object"))}
	for _, t := range tables[:min(len(tables), sqliteMaxTables)] {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		quoted := quoteIdent(t.name)
		var count int64
		if err := conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoted).Scan(&count); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			out = append(out, "", fmt.Sprintf("## %s", sqliteHeader(t.name)), strings.TrimSpace(t.sql),
				fmt.Sprintf("- *Unreadable: %s*", sqliteHeader(err.Error())))
			continue
		}
		out = append(out, "", fmt.Sprintf("## %s  (%s rows)", sqliteHeader(t.name), strs.Thousands(count)), strings.TrimSpace(t.sql))
		cols, preview, omittedCols, err := sqliteSample(ctx, conn, quoted, most)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			out = append(out, fmt.Sprintf("- *Unreadable: %s*", sqliteHeader(err.Error())))
			continue
		}
		if len(preview) == 0 {
			continue
		}
		headers := make([]string, len(cols))
		for i, col := range cols {
			headers[i] = sqliteHeader(col)
		}
		out = append(out, "| "+strings.Join(headers, " | ")+" |", "|"+strings.Repeat("---|", len(headers)))
		for _, row := range preview {
			cells := make([]string, len(row))
			for i, v := range row {
				cells[i] = sqliteCell(v)
			}
			out = append(out, "| "+strings.Join(cells, " | ")+" |")
		}
		if omittedCols > 0 {
			out = append(out, fmt.Sprintf("... %d more columns omitted", omittedCols))
		}
	}
	if len(tables) > sqliteMaxTables {
		out = append(out, fmt.Sprintf("\n... %d more tables omitted", len(tables)-sqliteMaxTables))
	}
	if len(others) > 0 {
		out = append(out, "", "## Indexes / views / triggers")
		for _, o := range others {
			out = append(out, "- "+o.kind+" "+sqliteHeader(o.name))
		}
	}
	out = append(out, "", "Query it with the terminal: sqlite3 <path> 'SELECT ...'  (or Python's sqlite3 module).")
	return strings.Join(out, "\n"), nil
}

// Resource bounds for reading untrusted SQLite tables.
const (
	// sqliteLeastValue is the minimum per-value byte limit enforced on untrusted databases.
	sqliteLeastValue = 1 << 20
	// sqliteSampleBudget caps estimated transient bytes evaluated by a single preview query (up to 3 evaluations per column).
	sqliteSampleBudget = 64 << 20
	// sqlitePreviewBudget caps total estimated transient bytes per row across all column chunks in a table preview.
	sqlitePreviewBudget = 1 << 30
)

// sqliteBlob represents a blob preview cell by its byte length.
type sqliteBlob int64

// sqliteSample fetches up to sqlitePreviewRows preview rows and their column names from table quoted on conn,
// returning the count of columns omitted when a wide table exceeds sqliteMaxCols or the preview work budget.
// Each cell is trimmed inside SQLite so large blobs and text values are never copied out of the database.
// Columns are read in bounded chunks using NOT INDEXED so every chunk scans rows in the same order.
func sqliteSample(ctx context.Context, conn *sql.Conn, quoted string, most int) ([]string, [][]any, int, error) {
	probe, err := conn.QueryContext(ctx, "SELECT * FROM "+quoted+" LIMIT 0")
	if err != nil {
		return nil, nil, 0, err
	}
	cols, err := probe.Columns()
	probe.Close()
	if err != nil {
		return nil, nil, 0, err
	}
	evalCost := 3 * max(most, 1)
	per := max(1, sqliteSampleBudget/evalCost)
	maxCols := min(len(cols), sqliteMaxCols, max(1, sqlitePreviewBudget/evalCost))
	omitted := len(cols) - maxCols
	cols = cols[:maxCols]
	var out [][]any
	for from := 0; from < len(cols); from += per {
		if ctx.Err() != nil {
			return nil, nil, 0, ctx.Err()
		}
		some := cols[from:min(from+per, len(cols))]
		exprs := make([]string, len(some))
		for i, c := range some {
			col := quoteIdent(c)
			exprs[i] = fmt.Sprintf("CASE typeof(%s) WHEN 'blob' THEN CAST(length(%s) AS BLOB) WHEN 'text' THEN substr(%s, 1, %d) ELSE %s END",
				col, col, col, 2*sqliteCellChars+1, col)
		}
		rows, err := conn.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s NOT INDEXED LIMIT %d", strings.Join(exprs, ", "), quoted,
			sqlitePreviewRows))
		if err != nil {
			return nil, nil, 0, err
		}
		at := 0
		for ; rows.Next(); at++ {
			vals := make([]any, len(some))
			ptrs := make([]any, len(some))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				rows.Close()
				return nil, nil, 0, err
			}
			for i, v := range vals {
				// Blobs arrive as ASCII byte-length strings.
				if digits, ok := v.([]byte); ok {
					size, _ := strconv.ParseInt(string(digits), 10, 64)
					vals[i] = sqliteBlob(size)
				}
			}
			if from == 0 {
				out = append(out, make([]any, 0, len(cols)))
			}
			if at < len(out) {
				out[at] = append(out[at], vals...)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, nil, 0, err
		}
		if at != len(out) {
			return nil, nil, 0, fmt.Errorf("inconsistent row count across columns: got %d rows, then %d", len(out), at)
		}
	}
	return cols, out, omitted, nil
}

// sqliteCell formats a single preview cell value for Markdown table output.
func sqliteCell(v any) string {
	var text string
	switch x := v.(type) {
	case nil:
		return "NULL"
	case sqliteBlob:
		return fmt.Sprintf("<blob %d bytes>", int64(x))
	case []byte:
		return fmt.Sprintf("<blob %d bytes>", len(x))
	case int64:
		text = strconv.FormatInt(x, 10)
	case float64:
		text = formatReal(x)
	case string:
		text = x
	default:
		text = fmt.Sprint(x)
	}
	text = sqliteHeader(text)
	return strs.Fit(text, sqliteCellChars, "...")
}

// sqliteHeader escapes Markdown table pipes and newlines in SQLite identifiers and inline messages.
func sqliteHeader(text string) string {
	text = strings.ReplaceAll(text, "\r\n", " ")
	text = strings.ReplaceAll(text, "\r", " ")
	text = strings.ReplaceAll(text, "\n", " ")
	return strings.ReplaceAll(text, "|", `\|`)
}

// formatReal formats a float64 using SQLite's shortest round-trip representation.
func formatReal(f float64) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	sci := strconv.FormatFloat(f, 'e', -1, 64)
	sign := ""
	if strings.HasPrefix(sci, "-") {
		sign, sci = "-", sci[1:]
	}
	mant, expText, _ := strings.Cut(sci, "e")
	exp, _ := strconv.Atoi(expText)
	digits := strings.Replace(mant, ".", "", 1)
	if exp < -4 || exp >= 16 {
		m := digits[:1]
		if len(digits) > 1 {
			m += "." + digits[1:]
		}
		expSign := "+"
		if exp < 0 {
			expSign, exp = "-", -exp
		}
		return fmt.Sprintf("%s%se%s%02d", sign, m, expSign, exp)
	}
	if exp < 0 {
		return sign + "0." + strings.Repeat("0", -exp-1) + digits
	}
	if len(digits) <= exp+1 {
		return sign + digits + strings.Repeat("0", exp+1-len(digits)) + ".0"
	}
	return sign + digits[:exp+1] + "." + digits[exp+1:]
}
