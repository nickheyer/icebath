package sqlitex

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"modernc.org/sqlite"
)

// Plan describes the changes needed to reconcile a database with its target schema.
type Plan struct {
	Missing []string
	Added   []string
	Dropped []Object
	adds    []string
}

// Mismatch reports why a database schema is incompatible with the expected schema and cannot be migrated in place.
type Mismatch struct {
	Reasons []string
}

func (m *Mismatch) Error() string {
	return "Database schema is incompatible because " + strings.Join(m.Reasons, ", and ") + "."
}

// Inspect compares the schema in q against want without modifying the database, returning *Mismatch if incompatible.
func Inspect(ctx context.Context, q Querier, want *Schema) (Plan, error) {
	have, err := Read(ctx, q)
	if err != nil {
		return Plan{}, err
	}
	p, reasons, err := want.plan(ctx, q, have)
	if err == nil && len(reasons) > 0 {
		err = &Mismatch{Reasons: reasons}
	}
	return p, err
}

// Reconcile migrates tx toward want in place by adding compatible columns and dropping obsolete or modified non-table objects so DDL can recreate them.
// Missing tables are left for the caller's DDL; incompatible schemas return *Mismatch so the caller can roll back.
func Reconcile(ctx context.Context, tx Querier, want *Schema) (Plan, error) {
	p, err := Inspect(ctx, tx, want)
	if err != nil {
		return p, err
	}
	for i, statement := range p.adds {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			if refused(err) {
				return p, &Mismatch{Reasons: []string{"column " + p.Added[i] + " cannot be added: " + strings.TrimSuffix(err.Error(), ".")}}
			}
			return p, err
		}
	}
	for _, o := range p.Dropped {
		kind := strings.ToUpper(o.Type)
		if o.Type == Virtual {
			kind = "TABLE"
		}
		if _, err := tx.ExecContext(ctx, "DROP "+kind+" IF EXISTS "+Quote(o.Name)); err != nil {
			return p, err
		}
	}
	return p, nil
}

// refused reports whether SQLite rejected a statement due to SQL semantics or constraints (SQLITE_ERROR or SQLITE_CONSTRAINT).
func refused(err error) bool {
	var problem *sqlite.Error
	if !errors.As(err, &problem) {
		return false
	}
	code := problem.Code() & 0xff
	return code == 1 || code == 19
}

// plan computes the migration Plan and incompatibility reasons between have and want.
func (want *Schema) plan(ctx context.Context, q Querier, have *Schema) (Plan, []string, error) {
	var p Plan
	var reasons []string
	shared := false
	for _, name := range slices.Sorted(maps.Keys(want.Tables)) {
		// Drop any non-table object colliding with an expected table name.
		if o, ok := have.Objects[name]; ok {
			p.Dropped = append(p.Dropped, o)
		}
		h, ok := have.Tables[name]
		if !ok {
			p.Missing = append(p.Missing, want.Tables[name].Name)
			continue
		}
		shared = true
		why, err := want.Tables[name].compare(ctx, q, h, &p)
		if err != nil {
			return p, nil, err
		}
		reasons = append(reasons, why...)
	}
	if !shared && len(have.Tables) > 0 && len(want.Tables) > 0 {
		reasons = append(reasons, "it contains unrelated tables and none of the expected tables")
	}
	for _, name := range slices.Sorted(maps.Keys(want.Objects)) {
		w := want.Objects[name]
		if _, ok := have.Tables[name]; ok {
			reasons = append(reasons, "table "+name+" conflicts with expected "+noun(w.Type))
			continue
		}
		if h, ok := have.Objects[name]; ok && (h.Type != w.Type || Normalize(h.SQL) != Normalize(w.SQL)) {
			p.Dropped = append(p.Dropped, h)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(have.Objects)) {
		_, object := want.Objects[name]
		_, table := want.Tables[name]
		if h := have.Objects[name]; !object && !table && h.Type != Virtual {
			p.Dropped = append(p.Dropped, h)
		}
	}
	// Drop triggers first because they may reference views or tables dropped later.
	rank := map[string]int{Trigger: 0, View: 1, Index: 2, Virtual: 3}
	slices.SortStableFunc(p.Dropped, func(a, b Object) int { return cmp.Compare(rank[a.Type], rank[b.Type]) })
	return p, reasons, nil
}

func noun(kind string) string {
	if kind == Virtual {
		return "virtual table"
	}
	return kind
}

// compare compares target table w against existing table h, appending addable columns to p and returning any incompatibility reasons.
func (w *Table) compare(ctx context.Context, q Querier, h *Table, p *Plan) ([]string, error) {
	var why []string
	say := func(format string, args ...any) { why = append(why, fmt.Sprintf(format, args...)) }
	if w.WithoutRowid != h.WithoutRowid || w.Strict != h.Strict {
		say("table %s uses different row storage options", w.Name)
	}
	if !slices.Equal(w.Key, h.Key) {
		say("table %s has a different primary key", w.Name)
	}
	if !slices.Equal(w.Unique, h.Unique) {
		say("table %s has different UNIQUE constraints", w.Name)
	}
	for _, check := range h.Checks {
		if !slices.Contains(w.Checks, check) {
			say("table %s has an unexpected CHECK constraint", w.Name)
			break
		}
	}
	held := map[string]Column{}
	for _, c := range h.Columns {
		held[strings.ToLower(c.Name)] = c
	}
	declared := map[string]bool{}
	var added []string
	for _, c := range w.Columns {
		name := strings.ToLower(c.Name)
		declared[name] = true
		hc, ok := held[name]
		if !ok {
			if w.addable(c) {
				p.Added = append(p.Added, w.Name+"."+c.Name)
				p.adds = append(p.adds, "ALTER TABLE "+Quote(w.Name)+" ADD COLUMN "+c.Definition)
				added = append(added, name)
			} else {
				say("column %s in table %s is missing and cannot be added", c.Name, w.Name)
			}
			continue
		}
		reason, err := w.differs(ctx, q, h, c, hc)
		if err != nil {
			return nil, err
		}
		if reason != "" {
			say("column %s in table %s %s", c.Name, w.Name, reason)
		}
	}
	for _, hc := range h.Columns {
		if !declared[strings.ToLower(hc.Name)] && hc.Hidden == 0 && hc.NotNull && hc.Default == "" && hc.Key == 0 {
			say("table %s has an extra NOT NULL column %s without a default", w.Name, hc.Name)
		}
	}
	// Inline REFERENCES constraints on newly added columns are created alongside those columns.
	var links, heldLinks []string
	for _, link := range w.Foreign {
		if !allIn(link.From, added) {
			links = append(links, link.Text)
		}
	}
	for _, link := range h.Foreign {
		heldLinks = append(heldLinks, link.Text)
	}
	if !slices.Equal(links, heldLinks) {
		say("table %s has different foreign keys", w.Name)
	}
	return why, nil
}

// addable reports whether c can be added via ALTER TABLE ADD COLUMN (non-key, non-unique, non-stored-generated, constant/non-null default when required, and inline REFERENCES without default).
func (w *Table) addable(c Column) bool {
	name := strings.ToLower(c.Name)
	switch {
	case c.Key > 0, c.Hidden == 3, slices.Contains(w.Unique, name):
		return false
	case c.NotNull && c.Default == "" && c.Hidden != 2:
		return false
	case strings.HasPrefix(c.Default, "("), c.Default == "current_time", c.Default == "current_date", c.Default == "current_timestamp":
		return false
	}
	for _, link := range w.Foreign {
		if slices.Contains(link.From, name) && (len(link.From) != 1 || !c.Links || c.Default != "") {
			return false
		}
	}
	return true
}

// differs returns a short incompatibility phrase if existing column hc differs incompatibly from declared column c.
func (w *Table) differs(ctx context.Context, q Querier, h *Table, c, hc Column) (string, error) {
	switch {
	case w.Strict && !strings.EqualFold(c.Type, hc.Type), affinity(c.Type) != affinity(hc.Type):
		return "has an incompatible column type", nil
	case c.Hidden != hc.Hidden:
		return "has a different generated mode", nil
	case c.Collation != hc.Collation:
		return "has a different collation", nil
	case c.Default != hc.Default:
		return "has a different default value", nil
	case c.Auto != hc.Auto || w.alias(c) != h.alias(hc):
		return "has different autoincrement behavior", nil
	case !c.NotNull && hc.NotNull:
		return "must allow NULL values", nil
	case c.NotNull && !hc.NotNull:
		var empty bool
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+Quote(h.Name)+` WHERE `+Quote(hc.Name)+` IS NULL)`).Scan(&empty); err != nil {
			return "", err
		}
		if empty {
			return "contains NULL values", nil
		}
	}
	return "", nil
}

// alias reports whether c is an explicit INTEGER PRIMARY KEY alias for rowid.
func (w *Table) alias(c Column) bool {
	return !w.WithoutRowid && len(w.Key) == 1 && w.Key[0] == strings.ToLower(c.Name) && strings.EqualFold(strings.TrimSpace(c.Type), "INTEGER") &&
		!c.Descending
}

// affinity returns the SQLite type affinity for a declared column type.
func affinity(declared string) string {
	t := strings.ToUpper(declared)
	switch {
	case strings.Contains(t, "INT"):
		return "integer"
	case strings.Contains(t, "CHAR"), strings.Contains(t, "CLOB"), strings.Contains(t, "TEXT"):
		return "text"
	case strings.Contains(t, "BLOB"), strings.TrimSpace(t) == "":
		return "blob"
	case strings.Contains(t, "REAL"), strings.Contains(t, "FLOA"), strings.Contains(t, "DOUB"):
		return "real"
	}
	return "numeric"
}

func allIn(names, set []string) bool {
	for _, name := range names {
		if !slices.Contains(set, name) {
			return false
		}
	}
	return len(names) > 0
}
