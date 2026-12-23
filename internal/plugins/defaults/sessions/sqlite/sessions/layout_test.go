package sessions

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// storedColumns returns the non-generated column names of table in order.
func storedColumns(table *sqlitex.Table) []string {
	var out []string
	for _, c := range table.Columns {
		if c.Hidden != 2 {
			out = append(out, c.Name)
		}
	}
	return out
}

// sameOrders reports whether two slices of column orders are equal element by element.
func sameOrders(a, b [][]string) bool {
	return slices.EqualFunc(a, b, func(x, y []string) bool { return slices.Equal(x, y) })
}

// driftingHistory exercises every edit operation: append, insert in middle, append-then-remove, and prepend.
var driftingHistory = layoutHistory{
	base: []string{"id", "source", "started_at"},
	events: []layoutEvent{
		{label: "01 2026-01-01T00:00Z title at the end", edits: []columnEdit{{add: true, column: "title", after: "started_at"}}},
		{label: "02 2026-01-02T00:00Z user_id after source", edits: []columnEdit{{add: true, column: "user_id", after: "source"}}},
		{label: "03 2026-01-03T00:00Z note after title", edits: []columnEdit{{add: true, column: "note", after: "title"}}},
		{label: "04 2026-01-04T00:00Z note removed", edits: []columnEdit{{column: "note"}}},
		{label: "05 2026-01-05T00:00Z model first", edits: []columnEdit{{add: true, column: "model"}}},
	},
}

// driftingSnapshots lists the declared snapshots for driftingHistory, oldest first.
var driftingSnapshots = [][]string{
	{"id", "source", "started_at"},
	{"id", "source", "started_at", "title"},
	{"id", "source", "user_id", "started_at", "title"},
	{"id", "source", "user_id", "started_at", "title", "note"},
	{"id", "source", "user_id", "started_at", "title"},
	{"model", "id", "source", "user_id", "started_at", "title"},
}

// driftingDDL builds a CREATE TABLE statement for columns in the specified order.
func driftingDDL(columns []string) string {
	defined := make([]string, len(columns))
	for i, c := range columns {
		defined[i] = sqlitex.Quote(c) + " TEXT"
	}
	return "CREATE TABLE drifting (" + strings.Join(defined, ", ") + ")"
}

// layoutSet collects replayed layouts keyed by comma-joined column names and fails on duplicates or replay errors.
func layoutSet(t *testing.T, h layoutHistory, accept func(layout []string, first int) bool) map[string][]string {
	t.Helper()
	layouts, err := h.layouts(accept)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]string{}
	for layout := range layouts {
		key := strings.Join(layout, ",")
		if _, ok := out[key]; ok {
			t.Errorf("replay emitted duplicate layout %s", key)
		}
		out[key] = layout
	}
	return out
}

// upgradedLayouts computes every column order reachable in real SQLite stores across snapshot creation and subsequent Reconcile upgrades.
func upgradedLayouts(t *testing.T) map[string][]string {
	t.Helper()
	ctx := t.Context()
	out := map[string][]string{}
	for first := range driftingSnapshots {
		later := len(driftingSnapshots) - first - 1
		// Each bit of opened selects a later snapshot that opens and reconciles the database.
		for opened := 0; opened < 1<<later; opened++ {
			db := openDB(t, "file::memory:")
			execer(t, db)(driftingDDL(driftingSnapshots[first]))
			for step := range later {
				if opened&(1<<step) == 0 {
					continue
				}
				next := driftingSnapshots[first+1+step]
				want, err := sqlitex.Declare(ctx, driftingDDL(next))
				if err != nil {
					t.Fatal(err)
				}
				tx, err := db.BeginTx(ctx, nil)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := sqlitex.Reconcile(ctx, tx, want); err != nil {
					tx.Rollback()
					t.Fatalf("reconciling store from %v to %v: %v", driftingSnapshots[first], next, err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			order := firstColumn(t, db, `SELECT name FROM pragma_table_info('drifting')`)
			out[strings.Join(order, ",")] = order
		}
	}
	return out
}

// TestHistoryReplaysToTheDeclaredSchema verifies that schemaHistory matches every declared table and its stored columns in order.
func TestHistoryReplaysToTheDeclaredSchema(t *testing.T) {
	t.Parallel()
	shape, err := declare(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(shape.Tables)) {
		if _, ok := schemaHistory()[name]; !ok {
			t.Errorf("table %s is declared in the schema but missing from schemaHistory in layout.go", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(schemaHistory())) {
		table, ok := shape.Tables[name]
		if !ok {
			t.Errorf("schemaHistory in layout.go has removed table %s; remove its entry", name)
			continue
		}
		for i, e := range schemaHistory()[name].events {
			fields := strings.Fields(e.label)
			if len(fields) < 3 {
				t.Errorf("event %d for %s has invalid label %q; expected number, timestamp, and summary", i+1, name, e.label)
				continue
			}
			if number, err := strconv.Atoi(fields[0]); err != nil || number != i+1 {
				t.Errorf("event %d for %s has sequence %s; append events in order", i+1, name, fields[0])
			}
			if _, err := time.Parse("2006-01-02T15:04Z", fields[1]); err != nil {
				t.Errorf("event %d for %s has invalid timestamp %s (want 2006-01-02T15:04Z)", i+1, name, fields[1])
			}
		}
		replayed, err := declaredColumns(name)
		if err != nil {
			t.Error(err)
			continue
		}
		declared := storedColumns(table)
		var missing, extra []string
		for _, column := range declared {
			if !slices.Contains(replayed, column) {
				missing = append(missing, column)
			}
		}
		for _, column := range replayed {
			if !slices.Contains(declared, column) {
				extra = append(extra, column)
			}
		}
		if len(missing) > 0 {
			t.Errorf("schema adds columns %v to %s missing from replayed history; append add edits to schemaHistory[%q] in layout.go",
				missing, name, name)
		}
		if len(extra) > 0 {
			t.Errorf("replayed history for %s includes dropped columns %v; append remove edits to schemaHistory[%q] in layout.go",
				name, extra, name)
		}
		if len(missing) == 0 && len(extra) == 0 && !slices.Equal(replayed, declared) {
			at := 0
			for at < len(replayed) && at < len(declared) && replayed[at] == declared[at] {
				at++
			}
			t.Errorf("columns for %s diverge at index %d (replayed %v, declared %v); append remove+add edits to schemaHistory[%q] in layout.go",
				name, at, replayed, declared, name)
		}
		layouts, err := reachableLayouts(name, nil)
		if err != nil {
			t.Error(err)
			continue
		}
		fresh := false
		for layout := range layouts {
			if slices.Equal(layout, declared) {
				fresh = true
				break
			}
		}
		if !fresh {
			t.Errorf("reachable layouts for %s do not include the declared layout", name)
		}
	}
}

func TestEditsReplayInOrder(t *testing.T) {
	t.Parallel()
	moved := layoutHistory{base: []string{"a", "b", "c"}, events: []layoutEvent{
		{label: "01 2026-02-01T00:00Z b moves to the end and d goes first", edits: []columnEdit{{column: "b"},
			{add: true, column: "b", after: "c"}, {add: true, column: "d"}}},
		{label: "02 2026-02-02T00:00Z e after a", edits: []columnEdit{{add: true, column: "e", after: "A"}}},
	}}
	for _, c := range []struct {
		history layoutHistory
		want    [][]string
	}{
		{driftingHistory, driftingSnapshots},
		{moved, [][]string{{"a", "b", "c"}, {"d", "a", "c", "b"}, {"d", "a", "e", "c", "b"}}},
	} {
		got, err := c.history.snapshots()
		if err != nil {
			t.Fatal(err)
		}
		if !sameOrders(got, c.want) {
			t.Errorf("snapshots(%v) = %v, want %v", c.history.base, got, c.want)
		}
		for _, snapshot := range got {
			for i := range snapshot {
				snapshot[i] = "changed"
			}
		}
		again, err := c.history.snapshots()
		if err != nil {
			t.Fatal(err)
		}
		if !sameOrders(again, c.want) {
			t.Errorf("snapshots(%v) after caller mutation = %v, want %v", c.history.base, again, c.want)
		}
	}
}

func TestBrokenHistoriesAreErrors(t *testing.T) {
	t.Parallel()
	broken := func(edits ...columnEdit) []layoutEvent {
		return []layoutEvent{{label: "01 2026-03-01T00:00Z broken", edits: edits}}
	}
	for _, c := range []struct {
		history layoutHistory
		text    string
	}{
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{column: "c"})},
			`event "01 2026-03-01T00:00Z broken": removes missing column c`},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, column: "c", after: "z"})},
			"adds column c after missing column z"},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, column: "B", after: "a"})},
			"adds existing column B"},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, after: "a"})}, "edit specifies an empty column name"},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, column: "c", after: "b"}, columnEdit{column: "c"},
			columnEdit{column: "c"})}, "removes missing column c"},
		{layoutHistory{base: []string{"a", "b", "A"}}, "base columns duplicate A"},
		{layoutHistory{base: []string{"a", ""}}, "base columns include an empty column name"},
	} {
		if _, err := c.history.snapshots(); err == nil || !strings.Contains(err.Error(), c.text) {
			t.Errorf("snapshots(%v) = %v, want substring %q", c.history, err, c.text)
		}
		if _, err := c.history.layouts(nil); err == nil || !strings.Contains(err.Error(), c.text) {
			t.Errorf("layouts(%v) = %v, want substring %q", c.history, err, c.text)
		}
	}
	_, err := layoutHistory{base: []string{"a"}, events: broken(columnEdit{column: "c"})}.snapshots()
	want := `cannot replay schema history for table drifting: event "01 2026-03-01T00:00Z broken": removes missing column c`
	if err == nil || replayError("drifting", err).Error() != want {
		t.Errorf("replayError = %v, want %s", err, want)
	}
	for name, run := range map[string]func() error{
		"declaredSnapshots": func() error { _, err := declaredSnapshots("no_such_table"); return err },
		"declaredColumns":   func() error { _, err := declaredColumns("no_such_table"); return err },
		"reachableLayouts":  func() error { _, err := reachableLayouts("no_such_table", nil); return err },
	} {
		if err := run(); err == nil || err.Error() != "unknown table no_such_table in schema history" {
			t.Errorf("%s for unknown table = %v", name, err)
		}
	}
	lower, err := declaredColumns("sessions")
	if err != nil {
		t.Fatal(err)
	}
	upper, err := declaredColumns("SESSIONS")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(lower, upper) {
		t.Errorf("declaredColumns(sessions) = %v, declaredColumns(SESSIONS) = %v", lower, upper)
	}
}

func TestLayoutsAreTheOrdersOfUpgradedStores(t *testing.T) {
	t.Parallel()
	want := upgradedLayouts(t)
	got := layoutSet(t, driftingHistory, nil)
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if _, ok := got[key]; !ok {
			t.Errorf("missing expected upgraded layout %s", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[key]; !ok {
			t.Errorf("unexpected layout %s not reachable from real upgrades", key)
		}
	}
	for _, key := range []string{
		"id,source,started_at,title,user_id",
		"id,source,started_at,user_id,title,model",
		"id,source,started_at,title,user_id,note,model",
		"model,id,source,user_id,started_at,title",
	} {
		if _, ok := got[key]; !ok {
			t.Errorf("missing expected layout %s", key)
		}
	}
}

func TestAcceptLeavesOutWhatGrowsFromARefusedOrder(t *testing.T) {
	t.Parallel()
	all := layoutSet(t, driftingHistory, nil)
	for _, c := range []struct {
		name   string
		refuse func(layout []string) bool
	}{
		{"layouts containing note", func(layout []string) bool { return slices.Contains(layout, "note") }},
		{"layouts exceeding five columns", func(layout []string) bool { return len(layout) > 5 }},
	} {
		var given [][]string
		calls := 0
		accept := func(layout []string, first int) bool {
			calls++
			switch {
			case first == 0:
				if !slices.ContainsFunc(driftingSnapshots, func(s []string) bool { return slices.Equal(s, layout) }) {
					t.Errorf("%s: accept called with first=0 on non-snapshot %v", c.name, layout)
				}
			case first < 0 || first >= len(layout):
				t.Errorf("%s: accept called with out-of-range first=%d on %v", c.name, first, layout)
			default:
				if !slices.ContainsFunc(given, func(g []string) bool { return slices.Equal(g, layout[:first]) }) {
					t.Errorf("%s: accept saw %v extended from unseen prefix %v", c.name, layout, layout[:first])
				}
			}
			return !c.refuse(layout)
		}
		layouts, err := driftingHistory.layouts(accept)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for layout := range layouts {
			given = append(given, layout)
			got[strings.Join(layout, ",")] = layout
		}
		want := map[string][]string{}
		for key, layout := range all {
			if !c.refuse(layout) {
				want[key] = layout
			}
		}
		if calls == 0 || len(want) == len(all) {
			t.Errorf("%s: accept called %d times and rejected %d of %d layouts", c.name, calls, len(all)-len(want), len(all))
		}
		if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
			t.Errorf("%s: got %v, want %v", c.name, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
	}
}

func TestLayoutsStartWithTheSnapshots(t *testing.T) {
	t.Parallel()
	layouts, err := driftingHistory.layouts(nil)
	if err != nil {
		t.Fatal(err)
	}
	var got [][]string
	for layout := range layouts {
		got = append(got, layout)
	}
	want := [][]string{driftingSnapshots[0], driftingSnapshots[1], driftingSnapshots[2], driftingSnapshots[3], driftingSnapshots[5]}
	if len(got) < len(want) || !sameOrders(got[:len(want)], want) {
		t.Fatalf("layouts prefix = %v, want %v", got[:min(len(got), len(want))], want)
	}
	for _, layout := range got[len(want):] {
		if slices.ContainsFunc(driftingSnapshots, func(s []string) bool { return slices.Equal(s, layout) }) {
			t.Errorf("snapshot %v emitted again after initial snapshots", layout)
		}
	}
}

func TestLayoutsStopWhenTheCallerStops(t *testing.T) {
	t.Parallel()
	all := layoutSet(t, driftingHistory, nil)
	layouts, err := driftingHistory.layouts(nil)
	if err != nil {
		t.Fatal(err)
	}
	for stop := 1; stop <= len(all); stop++ {
		n := 0
		for range layouts {
			if n++; n == stop {
				break
			}
		}
		if n != stop {
			t.Errorf("iteration stopped at %d layouts, want %d", n, stop)
		}
	}
	scrambling, err := driftingHistory.layouts(func(layout []string, first int) bool {
		for i := range layout {
			layout[i] = "changed by accept"
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	changed := map[string][]string{}
	for layout := range scrambling {
		changed[strings.Join(layout, ",")] = slices.Clone(layout)
		for i := range layout {
			layout[i] = "changed by caller"
		}
	}
	if !maps.EqualFunc(changed, all, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.Errorf("mutating yielded slices corrupted subsequent layouts: got %v, want %v",
			slices.Sorted(maps.Keys(changed)), slices.Sorted(maps.Keys(all)))
	}
}
