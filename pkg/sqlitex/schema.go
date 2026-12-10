// Package sqlitex manages SQLite schema inspection, in-place reconciliation, file locking, and recovery helpers.
package sqlitex

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strconv"
	"strings"
)

// Querier executes SQL queries against a database, connection, or transaction.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Schema represents a SQLite database schema, keyed by lowercased table and object names.
type Schema struct {
	Tables  map[string]*Table
	Objects map[string]Object
}

// Non-table SQLite schema object types.
const (
	Index   = "index"
	Trigger = "trigger"
	View    = "view"
	Virtual = "virtual"
)

// Object describes a SQLite index, trigger, view, or virtual table and its defining SQL statement.
type Object struct {
	Type, Name, Table, SQL string
}

// Table describes a SQLite table's columns, keys, constraints, and storage flags.
type Table struct {
	Name    string
	Columns []Column
	// Key lists primary key columns in order. Unique lists comma-joined UNIQUE column sets.
	Key    []string
	Unique []string
	// Foreign and Checks store normalized foreign key and CHECK constraints.
	Foreign []Link
	Checks  []string
	// WithoutRowid and Strict reflect WITHOUT ROWID and STRICT table options.
	WithoutRowid, Strict bool
}

// Link describes a table foreign key constraint.
type Link struct {
	From []string
	Text string
}

// Column describes a SQLite table column.
type Column struct {
	Name string
	// Type is the declared column type.
	Type    string
	NotNull bool
	// Default is the normalized default expression, or empty if unset.
	Default string
	// Key is the 1-based position in the primary key, or 0 if not part of it.
	Key int
	// Hidden is 0 for normal columns, 2 for virtual generated columns, and 3 for stored generated columns.
	Hidden int
	// Collation is the declared collation name, or empty when using the default.
	Collation string
	// Auto indicates AUTOINCREMENT, and Descending indicates a descending single-column primary key.
	Auto, Descending bool
	// Links reports whether the column definition declares an inline REFERENCES clause.
	Links bool
	// Definition is the raw column definition snippet from CREATE TABLE for ALTER TABLE ADD COLUMN.
	Definition string
}

// Declare builds an in-memory SQLite database from ddl and reads back its parsed Schema.
func Declare(ctx context.Context, ddl ...string) (*Schema, error) {
	db, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// Pin a single connection because each connection to "file::memory:" creates an independent database.
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	for _, statements := range ddl {
		if _, err := conn.ExecContext(ctx, statements); err != nil {
			return nil, err
		}
	}
	return Read(ctx, conn)
}

// Read inspects the SQLite schema from q.
func Read(ctx context.Context, q Querier) (*Schema, error) {
	kinds := map[string][3]string{}
	listed, err := rowsOf(ctx, q, 4, `SELECT name, type, wr, strict FROM pragma_table_list WHERE schema = 'main'`)
	if err != nil {
		return nil, err
	}
	for _, row := range listed {
		kinds[strings.ToLower(row[0])] = [3]string{row[1], row[2], row[3]}
	}
	stored, err := rowsOf(ctx, q, 4, `SELECT type, name, tbl_name, sql FROM sqlite_master WHERE sql IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	s := &Schema{Tables: map[string]*Table{}, Objects: map[string]Object{}}
	for _, row := range stored {
		kind, name, table, statement := row[0], row[1], row[2], row[3]
		key := strings.ToLower(name)
		if strings.HasPrefix(key, "sqlite_") {
			continue
		}
		switch {
		case kind == "table" && kinds[key][0] == "virtual":
			s.Objects[key] = Object{Type: Virtual, Name: name, Table: table, SQL: statement}
		case kind == "table" && kinds[key][0] == "table":
			t, err := readTable(ctx, q, name, statement)
			if err != nil {
				return nil, err
			}
			t.WithoutRowid, t.Strict = kinds[key][1] == "1", kinds[key][2] == "1"
			s.Tables[key] = t
		case kind == Index || kind == Trigger || kind == View:
			s.Objects[key] = Object{Type: kind, Name: name, Table: table, SQL: statement}
		}
	}
	return s, nil
}

// readTable loads table metadata from SQLite pragmas and parses statement for constraints and column definitions.
func readTable(ctx context.Context, q Querier, name, statement string) (*Table, error) {
	t := &Table{Name: name}
	definitions, checks := parseTable(statement)
	t.Checks = checks
	columns, err := rowsOf(ctx, q, 6, `SELECT name, type, "notnull", COALESCE(dflt_value, ''), pk, hidden FROM pragma_table_xinfo(?)`, name)
	if err != nil {
		return nil, err
	}
	keys := map[int]string{}
	for _, row := range columns {
		c := Column{Name: row[0], Type: row[1], NotNull: row[2] == "1", Default: Normalize(row[3]), Key: atoi(row[4]), Hidden: atoi(row[5])}
		if c.Default == "null" {
			c.Default = ""
		}
		if d, ok := definitions[strings.ToLower(c.Name)]; ok {
			c.Collation, c.Auto, c.Descending, c.Links, c.Definition = d.collation, d.auto, d.descending, d.links, d.text
			t.Checks = append(t.Checks, d.checks...)
		}
		if c.Key > 0 {
			keys[c.Key] = strings.ToLower(c.Name)
		}
		t.Columns = append(t.Columns, c)
	}
	for i := 1; i <= len(keys); i++ {
		t.Key = append(t.Key, keys[i])
	}
	uniques, err := rowsOf(ctx, q, 1, `SELECT name FROM pragma_index_list(?) WHERE origin = 'u'`, name)
	if err != nil {
		return nil, err
	}
	for _, row := range uniques {
		names, err := rowsOf(ctx, q, 1, `SELECT COALESCE(name, '') FROM pragma_index_info(?) ORDER BY seqno`, row[0])
		if err != nil {
			return nil, err
		}
		t.Unique = append(t.Unique, strings.ToLower(strings.Join(column(names), ",")))
	}
	links, err := rowsOf(ctx, q, 7, `SELECT id, "table", "from", COALESCE("to", ''), on_update, on_delete, "match" FROM pragma_foreign_key_list(?)
		ORDER BY id, seq`, name)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(links); {
		end := start
		var from, to []string
		for ; end < len(links) && links[end][0] == links[start][0]; end++ {
			from, to = append(from, strings.ToLower(links[end][2])), append(to, strings.ToLower(links[end][3]))
		}
		row := links[start]
		t.Foreign = append(t.Foreign, Link{From: from, Text: strings.ToLower(strings.Join(from, ",") + ">" + row[1] + "(" + strings.Join(to, ",") +
			") on update " + row[4] + " on delete " + row[5] + " match " + row[6])})
		start = end
	}
	slices.Sort(t.Unique)
	slices.Sort(t.Checks)
	slices.SortFunc(t.Foreign, func(a, b Link) int { return cmp.Compare(a.Text, b.Text) })
	return t, nil
}

// definition stores parsed column attributes from a CREATE TABLE statement.
type definition struct {
	text, collation         string
	checks                  []string
	auto, descending, links bool
}

// parseTable extracts column definitions and table-level CHECK constraints from a CREATE TABLE statement.
func parseTable(statement string) (map[string]definition, []string) {
	definitions := map[string]definition{}
	var checks []string
	for _, part := range parts(statement) {
		if len(part) == 0 {
			continue
		}
		// Table constraints begin with an unquoted SQL keyword, whereas column names matching keywords are quoted.
		if part[0].kind == word {
			switch part[0].norm() {
			case "constraint", "primary", "unique", "check", "foreign":
				checks = append(checks, checksOf(part)...)
				continue
			}
		}
		d := definition{text: statement[part[0].start:part[len(part)-1].end], checks: checksOf(part)}
		depth := 0
		for i, t := range part {
			switch {
			case t.kind == mark && t.text == "(":
				depth++
			case t.kind == mark && t.text == ")":
				depth--
			}
			switch t.norm() {
			case "references":
				// Ignore "references" inside nested CHECK or DEFAULT expressions.
				d.links = d.links || t.kind == word && depth == 0
			case "collate":
				if i+1 < len(part) {
					d.collation = strings.ToLower(unquote(part[i+1].text))
				}
			case "autoincrement":
				d.auto = true
			case "desc":
				d.descending = d.descending || i >= 2 && part[i-1].norm() == "key" && part[i-2].norm() == "primary"
			}
		}
		definitions[strings.ToLower(unquote(part[0].text))] = d
	}
	return definitions, checks
}

// parts splits the top-level comma-separated clauses inside a CREATE TABLE statement into token slices.
func parts(statement string) [][]token {
	tokens := tokenize(statement)
	var out [][]token
	depth, start := 0, 0
	for i, t := range tokens {
		if t.kind != mark {
			continue
		}
		switch t.text {
		case "(":
			if depth++; depth == 1 {
				start = i + 1
			}
		case ")":
			if depth == 1 {
				return append(out, tokens[start:i])
			}
			depth--
		case ",":
			if depth == 1 {
				out = append(out, tokens[start:i])
				start = i + 1
			}
		}
	}
	return out
}

// checksOf extracts normalized CHECK expressions from a column or constraint token slice.
func checksOf(part []token) []string {
	var out []string
	for i := 0; i+1 < len(part); i++ {
		if part[i].norm() != "check" || part[i+1].text != "(" {
			continue
		}
		depth, j := 0, i+1
		for ; j < len(part); j++ {
			switch part[j].text {
			case "(":
				depth++
			case ")":
				depth--
			}
			if depth == 0 {
				break
			}
		}
		out = append(out, joined(part[i+2:min(j, len(part))]))
		i = j
	}
	return out
}

// rowsOf executes query and returns up to n columns per row as strings.
func rowsOf(ctx context.Context, q Querier, n int, query string, args ...any) ([][]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]string
	for rows.Next() {
		values := make([]sql.NullString, n)
		pointers := make([]any, n)
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		row := make([]string, n)
		for i, value := range values {
			row[i] = value.String
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// column extracts the first element of each row.
func column(rows [][]string) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = row[0]
	}
	return out
}

// atoi parses text as an integer, returning 0 if invalid.
func atoi(text string) int {
	n, _ := strconv.Atoi(text)
	return n
}
