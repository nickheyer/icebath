package document

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"strings"

	_ "modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Budget limits for SQLite schema and preview row summaries.
const (
	sqlitePreviewRows = 5
	sqliteMaxTables   = 200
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
	uri, err := sqlitex.URI(file, "mode=ro&immutable=1")
	if err != nil {
		return "", err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return "", err
	}
	defer db.Close()
	if err := db.PingContext(ctx); err != nil {
		return "", err
	}
	out, err := sqliteOverview(ctx, db)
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

func sqliteOverview(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, "SELECT type, name, sql FROM sqlite_master WHERE sql IS NOT NULL ORDER BY type DESC, name")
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
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+quoted).Scan(&count); err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			out = append(out, "", fmt.Sprintf("## %s", sqliteHeader(t.name)), strings.TrimSpace(t.sql),
				fmt.Sprintf("- *Unreadable: %s*", sqliteHeader(err.Error())))
			continue
		}
		out = append(out, "", fmt.Sprintf("## %s  (%s rows)", sqliteHeader(t.name), formatCount64(count)), strings.TrimSpace(t.sql))
		cols, preview, err := sqlitePreview(ctx, db, quoted)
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
	}
	if len(tables) > sqliteMaxTables {
		out = append(out, fmt.Sprintf("\n... %d more tables omitted", len(tables)-sqliteMaxTables))
	}
	if len(others) > 0 {
		out = append(out, "", "## Indexes / views / triggers")
		for _, o := range others {
			out = append(out, "- "+o.kind+" "+o.name)
		}
	}
	out = append(out, "", "Query it with the terminal: sqlite3 <path> 'SELECT ...'  (or Python's sqlite3 module).")
	return strings.Join(out, "\n"), nil
}

// sqlitePreview fetches column names and up to sqlitePreviewRows rows, using unary '+' to preserve SQLite storage classes.
func sqlitePreview(ctx context.Context, db *sql.DB, quoted string) ([]string, [][]any, error) {
	probe, err := db.QueryContext(ctx, "SELECT * FROM "+quoted+" LIMIT 0")
	if err != nil {
		return nil, nil, err
	}
	cols, err := probe.Columns()
	probe.Close()
	if err != nil {
		return nil, nil, err
	}
	exprs := make([]string, len(cols))
	for i, c := range cols {
		exprs[i] = "+" + quoteIdent(c)
	}
	rows, err := db.QueryContext(ctx, fmt.Sprintf("SELECT %s FROM %s LIMIT %d", strings.Join(exprs, ", "), quoted, sqlitePreviewRows))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		out = append(out, vals)
	}
	return cols, out, rows.Err()
}

// sqliteCell formats a single preview cell value for Markdown table output.
func sqliteCell(v any) string {
	var text string
	switch x := v.(type) {
	case nil:
		return "NULL"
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

// formatCount64 formats an int64 row count with thousands separators.
func formatCount64(n int64) string {
	sign := ""
	if n < 0 {
		sign = "-"
		if n == math.MinInt64 {
			return "-9,223,372,036,854,775,808"
		}
		n = -n
	}
	raw := strconv.FormatInt(n, 10)
	if len(raw) <= 3 {
		return sign + raw
	}
	var b strings.Builder
	b.WriteString(sign)
	head := len(raw) % 3
	if head == 0 {
		head = 3
	}
	b.WriteString(raw[:head])
	for i := head; i < len(raw); i += 3 {
		b.WriteByte(',')
		b.WriteString(raw[i : i+3])
	}
	return b.String()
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
