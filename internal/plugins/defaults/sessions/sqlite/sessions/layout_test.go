package sessions

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// storedColumns returns the names of the declared table's columns that a row's record holds, in order. A column generated as it is read
// holds nothing in the record, so it is left out
func storedColumns(table *sqlitex.Table) []string {
	var out []string
	for _, c := range table.Columns {
		if c.Hidden != 2 {
			out = append(out, c.Name)
		}
	}
	return out
}

// sameOrders reports whether the two lists hold the same column orders in the same order
func sameOrders(a, b [][]string) bool {
	return slices.EqualFunc(a, b, func(x, y []string) bool { return slices.Equal(x, y) })
}

// driftingHistory is a column history with each kind of edit: a column added at the end, one added between two others, one added and then
// removed, which brings back an earlier order, and one added first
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

// driftingSnapshots are the column orders that driftingHistory declares, oldest first
var driftingSnapshots = [][]string{
	{"id", "source", "started_at"},
	{"id", "source", "started_at", "title"},
	{"id", "source", "user_id", "started_at", "title"},
	{"id", "source", "user_id", "started_at", "title", "note"},
	{"id", "source", "user_id", "started_at", "title"},
	{"model", "id", "source", "user_id", "started_at", "title"},
}

// driftingDDL returns the statement that makes the table drifting with the columns in order
func driftingDDL(columns []string) string {
	defined := make([]string, len(columns))
	for i, c := range columns {
		defined[i] = sqlitex.Quote(c) + " TEXT"
	}
	return "CREATE TABLE drifting (" + strings.Join(defined, ", ") + ")"
}

// layoutSet returns the orders that the replay of the history gives, by their names joined with commas, and fails the test when the
// replay can't run or gives an order twice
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
			t.Errorf("the replay gives the order %s twice", key)
		}
		out[key] = layout
	}
	return out
}

// upgradedLayouts returns the column orders that real stores of driftingHistory hold, by their names joined with commas: a store made at
// each snapshot and then opened by every choice of later snapshots, in order, which sqlitex.Reconcile brings to each of them
func upgradedLayouts(t *testing.T) map[string][]string {
	t.Helper()
	ctx := t.Context()
	out := map[string][]string{}
	for first := range driftingSnapshots {
		later := len(driftingSnapshots) - first - 1
		// Each bit of opened picks one later snapshot that opens the store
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
					t.Fatalf("opening a store made with %v by the columns %v: %v", driftingSnapshots[first], next, err)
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

// The history replays to the columns that the schema fragments declare, column for column and in order, for every table they declare and
// no other, and the events of each table are numbered in the order they were appended. The order that a new store has is among the orders
// the replay gives. A schema change that fails here needs an event in layout.go
func TestHistoryReplaysToTheDeclaredSchema(t *testing.T) {
	t.Parallel()
	shape, err := declare(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range slices.Sorted(maps.Keys(shape.Tables)) {
		if _, ok := schemaHistory[name]; !ok {
			t.Errorf("the schema declares the table %s, and schemaHistory in layout.go has no entry for it: add one with its columns in "+
				"declared order", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(schemaHistory)) {
		table, ok := shape.Tables[name]
		if !ok {
			t.Errorf("schemaHistory in layout.go has the table %s, which the schema does not declare: take its entry out", name)
			continue
		}
		for i, e := range schemaHistory[name].events {
			fields := strings.Fields(e.label)
			if len(fields) < 3 {
				t.Errorf("the event %d of %s is labelled %q, which lacks its number, its time or what changed", i+1, name, e.label)
				continue
			}
			if number, err := strconv.Atoi(fields[0]); err != nil || number != i+1 {
				t.Errorf("the event %d of %s is numbered %s: append each event at the end with the next number, never between two others",
					i+1, name, fields[0])
			}
			if _, err := time.Parse("2006-01-02T15:04Z", fields[1]); err != nil {
				t.Errorf("the event %d of %s has the time %s, which is not written as 2006-01-02T15:04Z", i+1, name, fields[1])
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
			t.Errorf("the schema declares %v in %s and the replayed history does not: append an event to schemaHistory[%q] in layout.go "+
				"that adds each of them after the column declared before it", missing, name, name)
		}
		if len(extra) > 0 {
			t.Errorf("the replayed history has %v in %s and the schema does not declare them: append an event to schemaHistory[%q] in "+
				"layout.go that removes them", extra, name, name)
		}
		if len(missing) == 0 && len(extra) == 0 && !slices.Equal(replayed, declared) {
			at := 0
			for at < len(replayed) && at < len(declared) && replayed[at] == declared[at] {
				at++
			}
			t.Errorf("the columns of %s part at position %d: the history replays %v and the schema declares %v. Append an event to "+
				"schemaHistory[%q] in layout.go that removes each moved column and adds it at its new place", name, at, replayed, declared, name)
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
			t.Errorf("no order that the replay gives for %s is the declared one, which every new store has", name)
		}
	}
}

// Each event's edits are made in order: an added column goes right after the column it names, or first, a removed column leaves the
// declared order, and names match without regard to case. The replay leaves the history unchanged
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
			t.Errorf("the replay of %v gives %v, want %v", c.history.base, got, c.want)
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
			t.Errorf("a second replay of %v gives %v after the first snapshots were changed, want %v", c.history.base, again, c.want)
		}
	}
}

// A history that can't be replayed is an error that says why, never a panic, and so is a table with no history. A table name matches
// without regard to case
func TestBrokenHistoriesAreErrors(t *testing.T) {
	t.Parallel()
	broken := func(edits ...columnEdit) []layoutEvent {
		return []layoutEvent{{label: "01 2026-03-01T00:00Z broken", edits: edits}}
	}
	for _, c := range []struct {
		history layoutHistory
		words   string
	}{
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{column: "c"})},
			`the event "01 2026-03-01T00:00Z broken" removes the column c, which the table does not have`},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, column: "c", after: "z"})},
			"adds the column c after z, which the table does not have"},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, column: "B", after: "a"})},
			"adds the column B, which the table has already"},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, after: "a"})}, "adds or removes a column with no name"},
		{layoutHistory{base: []string{"a", "b"}, events: broken(columnEdit{add: true, column: "c", after: "b"}, columnEdit{column: "c"},
			columnEdit{column: "c"})}, "removes the column c, which the table does not have"},
		{layoutHistory{base: []string{"a", "b", "A"}}, "the first column order names the column A twice"},
		{layoutHistory{base: []string{"a", ""}}, "the first column order has a column with no name"},
	} {
		if _, err := c.history.snapshots(); err == nil || !strings.Contains(err.Error(), c.words) {
			t.Errorf("the replay of %v gives %v, want an error with %q", c.history, err, c.words)
		}
		if _, err := c.history.layouts(nil); err == nil || !strings.Contains(err.Error(), c.words) {
			t.Errorf("the layouts of %v give %v, want an error with %q", c.history, err, c.words)
		}
	}
	_, err := layoutHistory{base: []string{"a"}, events: broken(columnEdit{column: "c"})}.snapshots()
	want := `The schema history of the table drifting can't be replayed, because the event "01 2026-03-01T00:00Z broken" removes the ` +
		"column c, which the table does not have."
	if err == nil || replayError("drifting", err).Error() != want {
		t.Errorf("the replay error reads %v, want %s", err, want)
	}
	for name, run := range map[string]func() error{
		"declaredSnapshots": func() error { _, err := declaredSnapshots("no_such_table"); return err },
		"declaredColumns":   func() error { _, err := declaredColumns("no_such_table"); return err },
		"reachableLayouts":  func() error { _, err := reachableLayouts("no_such_table", nil); return err },
	} {
		if err := run(); err == nil || err.Error() != "The schema history has no table no_such_table." {
			t.Errorf("%s of a table with no history gives %v", name, err)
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
		t.Errorf("sessions replays to %v and SESSIONS to %v", lower, upper)
	}
}

// The replay gives every column order that a real store of the table can hold, and no other: a store made at any snapshot and then
// opened by any later snapshots in order, which sqlitex.Reconcile brings to each by adding the columns the store lacks at the end. A
// column declared between two others comes last in a store made before it, and a removed column stays in the stores that hold it
func TestLayoutsAreTheOrdersOfUpgradedStores(t *testing.T) {
	t.Parallel()
	want := upgradedLayouts(t)
	got := layoutSet(t, driftingHistory, nil)
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if _, ok := got[key]; !ok {
			t.Errorf("a store can hold the columns %s, and the replay does not give that order", key)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(got)) {
		if _, ok := want[key]; !ok {
			t.Errorf("the replay gives the order %s, which no store holds", key)
		}
	}
	for _, key := range []string{
		"id,source,started_at,title,user_id",
		"id,source,started_at,user_id,title,model",
		"id,source,started_at,title,user_id,note,model",
		"model,id,source,user_id,started_at,title",
	} {
		if _, ok := got[key]; !ok {
			t.Errorf("the replay does not give the order %s", key)
		}
	}
}

// accept sees each snapshot from position 0 and each longer order from the length of the order it grew from, which the replay gave before
// it. An order that accept turns down is left out with every order that would grow from it, and the replay gives every other order
func TestAcceptLeavesOutWhatGrowsFromARefusedOrder(t *testing.T) {
	t.Parallel()
	all := layoutSet(t, driftingHistory, nil)
	for _, c := range []struct {
		name   string
		refuse func(layout []string) bool
	}{
		{"orders that hold note", func(layout []string) bool { return slices.Contains(layout, "note") }},
		{"orders of more than five columns", func(layout []string) bool { return len(layout) > 5 }},
	} {
		var given [][]string
		calls := 0
		accept := func(layout []string, first int) bool {
			calls++
			switch {
			case first == 0:
				if !slices.ContainsFunc(driftingSnapshots, func(s []string) bool { return slices.Equal(s, layout) }) {
					t.Errorf("%s: accept saw %v from position 0, which is no snapshot", c.name, layout)
				}
			case first < 0 || first >= len(layout):
				t.Errorf("%s: accept saw %v from position %d, which is outside it", c.name, layout, first)
			default:
				if !slices.ContainsFunc(given, func(g []string) bool { return slices.Equal(g, layout[:first]) }) {
					t.Errorf("%s: accept saw %v grown from %v, which the replay did not give before it", c.name, layout, layout[:first])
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
			t.Errorf("%s: accept was called %d times and refuses %d of %d orders", c.name, calls, len(all)-len(want), len(all))
		}
		if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want))) {
			t.Errorf("%s: the replay gives %v, want %v", c.name, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		}
	}
}

// The replay gives the snapshots first, oldest first and each order once, so an order that a later snapshot declares again comes where
// it was first declared and never again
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
		t.Fatalf("the replay starts with %v, want %v", got[:min(len(got), len(want))], want)
	}
	for _, layout := range got[len(want):] {
		if slices.ContainsFunc(driftingSnapshots, func(s []string) bool { return slices.Equal(s, layout) }) {
			t.Errorf("the replay gives the snapshot %v again after the snapshots", layout)
		}
	}
}

// A caller can stop the replay at any order, and a caller or an accept that changes an order it got changes nothing that the replay
// gives after it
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
			t.Errorf("the replay stopped after %d orders, want %d", n, stop)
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
			layout[i] = "changed by the caller"
		}
	}
	if !maps.EqualFunc(changed, all, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.Errorf("the replay gives %v after its orders were changed, want %v", slices.Sorted(maps.Keys(changed)), slices.Sorted(maps.Keys(all)))
	}
}
