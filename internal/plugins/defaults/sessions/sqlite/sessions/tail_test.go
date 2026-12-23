package sessions

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// lineageRead records one SQL statement executed during a read and its bound arguments.
type lineageRead struct {
	text string
	args []any
}

// lineageReadLog wraps a querier to record every SQL statement executed during a test.
type lineageReadLog struct {
	q     querier
	reads []lineageRead
}

func (l *lineageReadLog) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	l.reads = append(l.reads, lineageRead{text: query, args: args})
	return l.q.ExecContext(ctx, query, args...)
}

func (l *lineageReadLog) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	l.reads = append(l.reads, lineageRead{text: query, args: args})
	return l.q.QueryContext(ctx, query, args...)
}

func (l *lineageReadLog) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	l.reads = append(l.reads, lineageRead{text: query, args: args})
	return l.q.QueryRowContext(ctx, query, args...)
}

// lineageWide reports whether any argument in read is a JSON array containing more than one segment id.
func lineageWide(read lineageRead, segments []string) bool {
	for _, arg := range read.args {
		text, ok := arg.(string)
		if !ok {
			continue
		}
		var listed []string
		if json.Unmarshal([]byte(text), &listed) != nil {
			continue
		}
		named := 0
		for _, id := range listed {
			if slices.Contains(segments, id) {
				named++
			}
		}
		if named > 1 {
			return true
		}
	}
	return false
}

// lineageSorts runs EXPLAIN QUERY PLAN on multi-segment queries in log and returns any that use TEMP B-TREE along with the planned count.
func lineageSorts(t *testing.T, db *sql.DB, log *lineageReadLog, segments []string) ([]string, int) {
	t.Helper()
	var sorted []string
	planned := 0
	for _, read := range log.reads {
		if !lineageWide(read, segments) {
			continue
		}
		planned++
		rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+read.text, read.args...)
		if err != nil {
			t.Fatalf("%s: %v", read.text, err)
		}
		var steps []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			steps = append(steps, detail)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		rows.Close()
		if slices.ContainsFunc(steps, func(step string) bool { return strings.Contains(step, "TEMP B-TREE") }) {
			sorted = append(sorted, read.text+" ("+strings.Join(steps, "; ")+")")
		}
	}
	return sorted, planned
}

// tailLineage creates a compression lineage of segments sessions, each with count messages, carrying the last two messages forward in
// each continuation.
func tailLineage(t *testing.T, segments, count int) (*store, []string, func(string, ...any)) {
	t.Helper()
	ctx := t.Context()
	st, current, exec, _ := compressionStore(t, "")
	ids := []string{current}
	for i := range segments {
		own := make([]*sessionsv1.Message, count)
		for j := range own {
			role := sessionsv1.Role_ROLE_USER
			if j%2 == 1 {
				role = sessionsv1.Role_ROLE_ASSISTANT
			}
			own[j] = plainMessage(role, fmt.Sprintf("session %d message %d", i, j))
		}
		if err := st.Append(ctx, current, own...); err != nil {
			t.Fatal(err)
		}
		if i == segments-1 {
			break
		}
		carried := []*sessionsv1.Message{compressionSummary(fmt.Sprintf("summary %d", i))}
		for _, m := range own[max(0, count-2):] {
			carried = append(carried, &sessionsv1.Message{Role: m.GetRole(), Text: m.GetText(), Uid: m.GetUid()})
		}
		current = continuedFrom(t, st, current, carried...)
		ids = append(ids, current)
	}
	return st, ids, exec
}

// tailView pairs a session view with its SQL row filter and folding function.
type tailView struct {
	name   string
	view   sessions.View
	filter string
	fold   func([]placedRow) []placedRow
}

// tailViews returns the three lineage read views (Display, Model, All).
func tailViews() []tailView {
	return []tailView{
		{name: "display", view: sessions.Display, fold: func(rows []placedRow) []placedRow { return shown(rows, shownFold{Removed: true}) }},
		{name: "active rows", view: sessions.Model, filter: ` AND active = 1`, fold: foldGenerations},
		{name: "every row", view: sessions.All, fold: foldGenerations},
	}
}

// wholeLineagePage computes the expected page by folding all segments together.
func wholeLineagePage(t *testing.T, q querier, segments []string, read sessions.Read, v tailView) ([]shownEntry, bool) {
	t.Helper()
	states, err := lineageStates(t.Context(), q, segments, v.filter)
	if err != nil {
		t.Fatal(err)
	}
	return pageShown(shownEntries(v.fold(states)), read.Limit, read.Offset, read.Latest, read.Before)
}

// lineageWalk pages backward from the newest end, comparing tailPage against full-lineage reads and returning walked entries and tail hits.
func lineageWalk(t *testing.T, q querier, segments []string, v tailView, limit int) ([]shownEntry, int) {
	t.Helper()
	read := sessions.Read{View: v.view, Limit: &limit, Latest: true}
	var walked []shownEntry
	answered := 0
	for range 1000 {
		want, more := wholeLineagePage(t, q, segments, read, v)
		got, ok, err := tailPage(t.Context(), q, segments, read, v.filter, v.fold)
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			answered++
			if !slices.Equal(got, want) || !more {
				t.Fatalf("%s, limit %d: tailPage returned %v before %v, want %v with more=%v", v.name, limit, got, read.Before, want, more)
			}
		}
		walked = append(slices.Clone(want), walked...)
		if !more || len(want) == 0 {
			return walked, answered
		}
		next := sessions.CursorFor(want[0].Position, want[0].First, v.view, segments[0])
		read.Before = &next
	}
	t.Fatalf("%s, limit %d: walk did not reach the oldest message", v.name, limit)
	return nil, 0
}

// tailPage matches full-lineage reads when applicable and declines non-latest, unbounded, negative, single-segment, or root-reaching reads.
func TestTailPageIsTheWholeReadsPage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, segments, _ := tailLineage(t, 6, 12)
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, v := range tailViews() {
		for limit := range 6 {
			for offset := range 4 {
				read := sessions.Read{View: v.view, Limit: &limit, Offset: offset, Latest: true}
				got, ok, err := tailPage(ctx, db, segments, read, v.filter, v.fold)
				if err != nil {
					t.Fatal(err)
				}
				want, more := wholeLineagePage(t, db, segments, read, v)
				if ok && (!slices.Equal(got, want) || !more) {
					t.Errorf("%s, limit %d, offset %d: tailPage returned %v, want %v with more=%v", v.name, limit, offset, got, want, more)
				}
			}
		}
		three, negative, all := 3, -1, 1000
		if _, ok, err := tailPage(ctx, db, segments, sessions.Read{View: v.view, Limit: &three, Latest: true}, v.filter, v.fold); err != nil || !ok {
			t.Errorf("%s: expected tailPage to handle newest page (err=%v)", v.name, err)
		}
		for i, read := range []sessions.Read{
			{View: v.view, Limit: &three},
			{View: v.view, Latest: true},
			{View: v.view, Limit: &negative, Latest: true},
			{View: v.view, Limit: &three, Offset: -1, Latest: true},
			{View: v.view, Limit: &all, Latest: true},
		} {
			if page, ok, err := tailPage(ctx, db, segments, read, v.filter, v.fold); err != nil || ok {
				t.Errorf("%s: read %d unexpectedly handled by tailPage: %v (%v)", v.name, i, page, err)
			}
		}
		if page, ok, err := tailPage(ctx, db, segments[:1], sessions.Read{View: v.view, Limit: &three, Latest: true}, v.filter, v.fold); err != nil || ok {
			t.Errorf("%s: single-segment lineage unexpectedly handled by tailPage: %v (%v)", v.name, page, err)
		}
	}
}

// Walking backward via page cursors reproduces the entire lineage in display order across all view modes and page sizes.
func TestTailCursorWalkIsTheWholeLineage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, segments, _ := tailLineage(t, 6, 12)
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	for _, v := range tailViews() {
		states, err := lineageStates(ctx, db, segments, v.filter)
		if err != nil {
			t.Fatal(err)
		}
		whole := shownEntries(v.fold(states))
		for _, limit := range []int{1, 4, 15} {
			walked, answered := lineageWalk(t, db, segments, v, limit)
			if !slices.Equal(walked, whole) {
				t.Errorf("%s, limit %d: walked %v, want %v", v.name, limit, walked, whole)
			}
			if answered == 0 {
				t.Errorf("%s, limit %d: tailPage answered 0 pages", v.name, limit)
			}
		}
	}
}

// Reach expands past copies of earlier messages in the newest segment, including removed copies that hide the message, while preserving
// full-lineage cursor walk accuracy.
func TestTailReachCoversCopiesOfEarlierMessages(t *testing.T) {
	t.Parallel()
	own := func(prefix string, count int) []*sessionsv1.Message {
		out := make([]*sessionsv1.Message, count)
		for i := range out {
			out[i] = plainMessage(sessionsv1.Role_ROLE_USER, fmt.Sprintf("%s %d", prefix, i))
		}
		return out
	}
	for _, shape := range []string{"a late copy", "copies of a taken-back message"} {
		t.Run(shape, func(t *testing.T) {
			ctx := t.Context()
			st, segments, exec := tailLineage(t, 3, 6)
			tip := segments[len(segments)-1]
			early, err := st.Messages(ctx, segments[0], sessions.All)
			if err != nil || len(early) == 0 {
				t.Fatalf("first segment Messages = %v (%v)", early, err)
			}
			copyOf := func(text string) *sessionsv1.Message {
				return &sessionsv1.Message{Role: early[0].GetRole(), Text: text, Uid: early[0].GetUid()}
			}
			list := append([]*sessionsv1.Message{copyOf("an early message again")}, own("later", 6)...)
			var newer *sessionsv1.Message
			if shape != "a late copy" {
				newer = copyOf("the early message once more")
				list = append(append(list, newer), own("last", 6)...)
			}
			if err := st.Append(ctx, tip, list...); err != nil {
				t.Fatal(err)
			}
			if newer != nil {
				exec(`UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, newer.GetId())
			}
			db, done, err := st.read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			for _, v := range tailViews() {
				states, err := lineageStates(ctx, db, segments, v.filter)
				if err != nil {
					t.Fatal(err)
				}
				whole := shownEntries(v.fold(states))
				for _, limit := range []int{1, 2, 3, 7} {
					walked, answered := lineageWalk(t, db, segments, v, limit)
					if !slices.Equal(walked, whole) {
						t.Errorf("%s, limit %d: walked %v, want %v", v.name, limit, walked, whole)
					}
					if limit < 6 && answered == 0 {
						t.Errorf("%s, limit %d: tailPage answered 0 pages", v.name, limit)
					}
				}
			}
		})
	}
}

// tailPage reads row states only from the newest segment when the page does not cross earlier segments' reach.
func TestTailPageReadsTheNewestSessionAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, segments, _ := tailLineage(t, 6, 40)
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	newest, err := json.Marshal(segments[len(segments)-1:])
	if err != nil {
		t.Fatal(err)
	}
	limit := 15
	for _, v := range tailViews() {
		log := &lineageReadLog{q: db}
		page, ok, err := tailPage(ctx, log, segments, sessions.Read{View: v.view, Limit: &limit, Latest: true}, v.filter, v.fold)
		if err != nil || !ok || len(page) != limit {
			t.Fatalf("%s: tailPage returned %d messages, ok=%v (%v)", v.name, len(page), ok, err)
		}
		folds := 0
		for _, read := range log.reads {
			if !strings.Contains(read.text, "model_only FROM messages") {
				continue
			}
			folds++
			if len(read.args) != 1 || read.args[0] != string(newest) {
				t.Errorf("%s: tailPage folded rows from %v, want newest segment only", v.name, read.args)
			}
		}
		if folds != 1 || len(log.reads) != len(segments)+1 {
			t.Errorf("%s: tailPage ran %d queries and %d state reads, want 1 max-id probe per earlier segment, 1 uid probe, and 1 state read",
				v.name, len(log.reads), folds)
		}
	}
}

// Multi-segment lineage queries (tail, full lineage, ancestor prefix, stored generations, handoff, replay, and worker history) never use a
// temporary B-tree in SQLite query plans, with or without ANALYZE statistics.
func TestLineageReadsSortNothing(t *testing.T) {
	t.Parallel()
	for _, analyzed := range []bool{false, true} {
		t.Run(fmt.Sprintf("analyzed %v", analyzed), func(t *testing.T) {
			ctx := t.Context()
			st, segments, exec := tailLineage(t, 3, 12)
			if analyzed {
				exec(`ANALYZE`)
			}
			db, done, err := st.read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer done()
			log := &lineageReadLog{q: db}
			limit := 3
			for _, v := range tailViews() {
				for _, read := range []sessions.Read{{View: v.view, Limit: &limit, Latest: true}, {View: v.view}} {
					if _, _, err := lineagePage(ctx, log, segments, read); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := ancestorPrefix(ctx, log, segments[len(segments)-1]); err != nil {
				t.Fatal(err)
			}
			listed, err := storedIDs(segments)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := storedGenerations(ctx, log, listed); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(ctx, `SELECT id FROM messages ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			ids, err := collectIDs(rows)
			if err != nil {
				t.Fatal(err)
			}
			asked, err := storedIDs(ids)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handoffRows(ctx, log, asked, listed); err != nil {
				t.Fatal(err)
			}
			for _, view := range []sessions.View{sessions.Display, sessions.Model, sessions.All} {
				if _, err := replayRows(ctx, log, segments, view); err != nil {
					t.Fatal(err)
				}
			}
			for _, read := range []workers.HistoryRead{{Target: segments[len(segments)-1], Ancestors: true, Compacted: true},
				{Target: segments[len(segments)-1], Ancestors: true, Compacted: true, Inactive: true},
				{Target: segments[len(segments)-1], Ancestors: true}, {Target: segments[len(segments)-1], Ancestors: true, Inactive: true}} {
				if _, err := historyRows(ctx, log, read); err != nil {
					t.Fatal(err)
				}
			}
			sorted, planned := lineageSorts(t, db, log, segments)
			if planned == 0 {
				t.Fatal("no query spanned multiple segments")
			}
			for _, read := range sorted {
				t.Errorf("lineage query uses TEMP B-TREE: %s", read)
			}
		})
	}
}
