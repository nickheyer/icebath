package sessions

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// readPage reads a page for session and fails the test on error.
func readPage(t *testing.T, st *store, id string, read sessions.Read) sessions.Page {
	t.Helper()
	page, err := st.Page(t.Context(), id, read)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func pageTexts(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetText()
	}
	return out
}

func limitOf(n int) *int {
	return &n
}

// numbered returns count alternating user/assistant messages starting at prefix-<from>.
func numbered(prefix string, from, count int) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, count)
	for i := range out {
		role := sessionsv1.Role_ROLE_USER
		if (from+i)%2 == 1 {
			role = sessionsv1.Role_ROLE_ASSISTANT
		}
		out[i] = plainMessage(role, fmt.Sprintf("%s-%d", prefix, from+i))
	}
	return out
}

// numberedTexts returns texts formatted as prefix-<from>..<to-1>.
func numberedTexts(prefix string, from, to int) []string {
	var out []string
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("%s-%d", prefix, i))
	}
	return out
}

// walkBack pages backward from latest using Next cursors and returns messages oldest-first, failing if Next is missing or unexpectedly set.
func walkBack(t *testing.T, st *store, id string, read sessions.Read) []*sessionsv1.Message {
	t.Helper()
	var pages [][]*sessionsv1.Message
	for range 100 {
		page := readPage(t, st, id, read)
		pages = append(pages, page.Messages)
		if !page.More {
			if page.Next != nil {
				t.Errorf("last page returned unexpected cursor %+v", *page.Next)
			}
			break
		}
		if page.Next == nil {
			t.Fatal("page with More=true returned nil Next cursor")
		}
		read.Before = page.Next
	}
	var out []*sessionsv1.Message
	for i := len(pages) - 1; i >= 0; i-- {
		out = append(out, pages[i]...)
	}
	return out
}

// withdrawRow marks row message as withdrawn (neither active nor compacted).
func withdrawRow(t *testing.T, st *store, row int64) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `UPDATE messages SET active = 0, compacted = 0 WHERE id = ?`, row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// continueWith creates a compression continuation with the last carry active model messages, appends extra messages, and returns the continuation ID.
func continueWith(t *testing.T, st *store, parent string, carry int, more ...*sessionsv1.Message) string {
	t.Helper()
	ctx := t.Context()
	model, err := st.Messages(ctx, parent, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	var carried []*sessionsv1.Message
	for _, m := range model[max(0, len(model)-carry):] {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id, copied.Time = 0, nil
		carried = append(carried, copied)
	}
	child, err := st.Continue(ctx, parent, revisionOf(t, st, parent), &sessionsv1.Session{}, carried)
	if err != nil {
		t.Fatal(err)
	}
	if len(more) > 0 {
		if err := st.Append(ctx, child.GetId(), more...); err != nil {
			t.Fatal(err)
		}
	}
	return child.GetId()
}

// refusedAt fails unless err is an invalid_params refusal for field.
func refusedAt(t *testing.T, err error, field string) {
	t.Helper()
	refusal, ok := fault.Refused(err)
	if !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != field {
		t.Errorf("read failed with %v, want invalid_params refusal on %s", err, field)
	}
}

// pageShown handles slice bounds and cursor stops (matching First/Rep or falling back to >= Position)
// (upstream lineage_tail.py slice_lineage_rows and legacy_display.py).
func TestPageShownCutsTheWayASliceDoes(t *testing.T) {
	t.Parallel()
	entries := make([]shownEntry, 5)
	for i := range entries {
		place := int64(i+1) * 10
		entries[i] = shownEntry{First: place, Rep: place + 1, Position: place}
	}
	cursor := func(position, durable int64) *sessions.Cursor {
		c := sessions.CursorFor(position, durable, sessions.Display, "session")
		return &c
	}
	cases := []struct {
		name   string
		limit  *int
		offset int
		latest bool
		before *sessions.Cursor
		want   []int64
		more   bool
	}{
		{"forward", limitOf(2), 1, false, nil, []int64{20, 30}, true},
		{"forward to the end", limitOf(2), 3, false, nil, []int64{40, 50}, false},
		{"forward without a limit", nil, 2, false, nil, []int64{30, 40, 50}, false},
		{"forward past the end", limitOf(2), 9, false, nil, nil, false},
		{"latest", limitOf(2), 0, true, nil, []int64{40, 50}, true},
		{"latest after an offset", limitOf(2), 1, true, nil, []int64{30, 40}, true},
		{"latest with room to spare", limitOf(9), 0, true, nil, []int64{10, 20, 30, 40, 50}, false},
		{"latest without a limit", nil, 1, true, nil, []int64{10, 20, 30, 40}, false},
		{"latest past the start", limitOf(2), 9, true, nil, nil, false},
		{"latest with a negative limit", limitOf(-1), 0, true, nil, []int64{20, 30, 40, 50}, false},
		{"latest with a negative offset", limitOf(3), -1, true, nil, []int64{10}, false},
		{"latest with a negative offset and no limit", nil, -2, true, nil, []int64{10, 20}, false},
		{"forward with a negative limit", limitOf(-2), 0, false, nil, []int64{10, 20, 30}, false},
		{"forward with a negative offset", limitOf(1), -2, false, nil, []int64{40}, false},
		{"cursor on a first row", limitOf(2), 0, true, cursor(999, 40), []int64{20, 30}, true},
		{"cursor on a returned row", limitOf(2), 0, true, cursor(999, 31), []int64{10, 20}, false},
		{"cursor on a first row placed before its position", limitOf(2), 0, true, cursor(45, 20), []int64{10}, false},
		{"cursor by its position", limitOf(2), 0, true, cursor(35, 7), []int64{20, 30}, true},
		{"cursor past every position", limitOf(2), 0, true, cursor(999, 7), []int64{40, 50}, true},
		{"cursor without a limit", nil, 0, true, cursor(35, 7), []int64{10, 20, 30}, false},
		{"cursor with a negative limit", limitOf(-1), 0, true, cursor(35, 7), nil, true},
	}
	for _, c := range cases {
		page, more := pageShown(entries, c.limit, c.offset, c.latest, c.before)
		var got []int64
		for _, e := range page {
			got = append(got, e.First)
		}
		if !slices.Equal(got, c.want) || more != c.more {
			t.Errorf("%s: page = %v (more=%v), want %v (more=%v)", c.name, got, more, c.want, c.more)
		}
	}
}

// Latest Display pages emit cursors immune to subsequent appends, terminate with More=false on exact page boundaries,
// omit cursors on offset or zero-limit reads, and reject invalid or foreign cursors
// (upstream test_transcript_cursor_paging_contract.py).
func TestPageWalksBackFromTheNewestMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	base := numbered("base", 0, 20)
	if err := st.Append(ctx, id, base...); err != nil {
		t.Fatal(err)
	}
	read := sessions.Read{View: sessions.Display, Limit: limitOf(7), Latest: true, Lineage: true}
	first := readPage(t, st, id, read)
	if got := pageTexts(first.Messages); !slices.Equal(got, numberedTexts("base", 13, 20)) || !first.More || first.Next == nil {
		t.Fatalf("newest page = %q, More=%v, Next=%v", got, first.More, first.Next)
	}
	if next := first.Next; next.Position != base[13].GetId() || next.Durable != base[13].GetId() || next.View != sessions.Display ||
		next.Tag != sessions.LineageTag(id) {
		t.Errorf("cursor = %+v, want position and durable ID %d under session tag", *next, base[13].GetId())
	}
	if err := st.Append(ctx, id, numbered("live", 0, 5)...); err != nil {
		t.Fatal(err)
	}
	decoded, err := sessions.DecodeCursor(first.Next.Encode())
	if err != nil {
		t.Fatal(err)
	}
	read.Before = &decoded
	second := readPage(t, st, id, read)
	if got := pageTexts(second.Messages); !slices.Equal(got, numberedTexts("base", 6, 13)) || !second.More || second.Next == nil {
		t.Fatalf("page before cursor = %q, More=%v, Next=%v", got, second.More, second.Next)
	}
	read.Before = second.Next
	third := readPage(t, st, id, read)
	if got := pageTexts(third.Messages); !slices.Equal(got, numberedTexts("base", 0, 6)) || third.More || third.Next != nil {
		t.Errorf("oldest page = %q, More=%v, Next=%v", got, third.More, third.Next)
	}

	forward := readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(5), Offset: 5})
	if got := pageTexts(forward.Messages); !slices.Equal(got, numberedTexts("base", 5, 10)) || !forward.More || forward.Next != nil {
		t.Errorf("offset page = %q, More=%v, Next=%v", got, forward.More, forward.Next)
	}
	// Negative limit returns all displayed messages, matching SQLite.
	every := readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(-1), Latest: true})
	if got, want := pageTexts(every.Messages), append(numberedTexts("base", 0, 20), numberedTexts("live", 0, 5)...); !slices.Equal(got, want) ||
		every.More {
		t.Errorf("negative limit = %q (More=%v), want %q", got, every.More, want)
	}
	zero := readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(0), Latest: true, Lineage: true})
	if len(zero.Messages) != 0 || zero.More || zero.Next != nil {
		t.Errorf("limit 0 returned %d messages, More=%v, Next=%v", len(zero.Messages), zero.More, zero.Next)
	}

	exact := ownedTestSession(t, st)
	if err := st.Append(ctx, exact, numbered("exact", 0, 10)...); err != nil {
		t.Fatal(err)
	}
	whole := sessions.Read{View: sessions.Display, Limit: limitOf(5), Latest: true, Lineage: true}
	page := readPage(t, st, exact, whole)
	if !page.More || page.Next == nil {
		t.Fatalf("newest of two full pages: More=%v, Next=%v", page.More, page.Next)
	}
	whole.Before = page.Next
	page = readPage(t, st, exact, whole)
	if got := pageTexts(page.Messages); !slices.Equal(got, numberedTexts("exact", 0, 5)) || page.More || page.Next != nil {
		t.Errorf("oldest of two full pages = %q, More=%v, Next=%v", got, page.More, page.Next)
	}

	_, err = st.Page(ctx, exact, sessions.Read{View: sessions.Display, Limit: limitOf(3), Latest: true, Lineage: true, Before: first.Next})
	refusedAt(t, err, "before")
	_, err = st.Page(ctx, id, sessions.Read{View: sessions.Display, Limit: limitOf(3), Offset: 1, Latest: true, Before: first.Next})
	refusedAt(t, err, "before")
	_, err = st.Page(ctx, id, sessions.Read{View: sessions.Model, Limit: limitOf(3), Latest: true, Before: first.Next})
	refusedAt(t, err, "before")
	_, err = st.Page(ctx, id, sessions.Read{View: sessions.Display, After: base[2].GetId()})
	refusedAt(t, err, "after")
	_, err = st.Page(ctx, id, sessions.Read{View: sessions.Display, Previews: &sessions.Previews{}})
	refusedAt(t, err, "tool_preview_chars")
}

// A cursor targeting a subsequently withdrawn row falls back cleanly to its position
// (upstream test_transcript_cursor_paging_contract.py test_deleted_or_rewound_boundary_row_falls_back_cleanly).
func TestPageFallsBackPastATakenBackBoundary(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	if err := st.Append(t.Context(), id, numbered("row", 0, 10)...); err != nil {
		t.Fatal(err)
	}
	read := sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true}
	first := readPage(t, st, id, read)
	if got := pageTexts(first.Messages); !slices.Equal(got, numberedTexts("row", 6, 10)) {
		t.Fatalf("newest page = %q", got)
	}
	withdrawRow(t, st, first.Messages[0].GetId())
	read.Before = first.Next
	second := readPage(t, st, id, read)
	if got := pageTexts(second.Messages); !slices.Equal(got, numberedTexts("row", 2, 6)) || !second.More {
		t.Errorf("page before withdrawn boundary = %q, More=%v", got, second.More)
	}
}

// Compacted and doubly-compacted messages retain their first row's position across page walks and continuation lineages,
// and cursors naming any row in a compacted message resolve below that message's slot.
func TestPagedPrunedMessagesShowTheirBodyOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	user, agent := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	ask1, call1, result1, answer1 := plainMessage(user, "ask one"), callMessage("call-1", "{}"), resultMessage("call-1", "first output"),
		plainMessage(agent, "answer one")
	ask2, call2, result2, answer2 := plainMessage(user, "ask two"), callMessage("call-2", "{}"), resultMessage("call-2", "second output"),
		plainMessage(agent, "answer two")
	ask3, answer3 := plainMessage(user, "ask three"), plainMessage(agent, "answer three")
	order := []*sessionsv1.Message{ask1, call1, result1, answer1, ask2, call2, result2, answer2, ask3, answer3}
	if err := st.Append(ctx, id, order...); err != nil {
		t.Fatal(err)
	}
	once := pruneRow(t, st, result1.GetId(), "[pruned]")
	twice := pruneRow(t, st, result2.GetId(), "[pruned once]")
	shortened := pruneRow(t, st, result2.GetId(), "[pruned twice]")
	display := shownMessages(t, st, id)
	want := []int64{ask1.GetId(), call1.GetId(), once, answer1.GetId(), ask2.GetId(), call2.GetId(), twice, answer2.GetId(), ask3.GetId(),
		answer3.GetId()}
	if got := rowIDList(display); !slices.Equal(got, want) {
		t.Fatalf("display = %v, want %v", got, want)
	}
	for limit := 1; limit <= len(order); limit++ {
		walked := walkBack(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(limit), Latest: true})
		if got := rowIDList(walked); !slices.Equal(got, want) {
			t.Errorf("limit=%d pages returned rows %v, want %v", limit, got, want)
		}
		if got := pageTexts(walked); !slices.Equal(got, pageTexts(display)) {
			t.Errorf("limit=%d pages returned %q, want %q", limit, got, pageTexts(display))
		}
	}

	// Four-message pages align on compacted messages, with each cursor pointing to the message's first row.
	read := sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true}
	first := readPage(t, st, id, read)
	if first.Messages[0].GetId() != twice || first.Next == nil || first.Next.Durable != result2.GetId() || first.Next.Position != result2.GetId() {
		t.Fatalf("newest page starts at row %d with cursor %v, want doubly-compacted row %d and first row %d",
			first.Messages[0].GetId(), first.Next, twice, result2.GetId())
	}
	read.Before = first.Next
	second := readPage(t, st, id, read)
	if body := second.Messages[0]; body.GetId() != once || body.GetText() != "first output" || second.Next == nil ||
		second.Next.Durable != result1.GetId() {
		t.Errorf("next page starts at row %d (%q) with cursor %v, want compacted row %d", body.GetId(), body.GetText(), second.Next, once)
	}
	for _, named := range []int64{twice, shortened} {
		at := sessions.CursorFor(1, named, sessions.Display, id)
		page := readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(3), Latest: true, Before: &at})
		if got, want := rowIDList(page.Messages), []int64{answer1.GetId(), ask2.GetId(), call2.GetId()}; !slices.Equal(got, want) {
			t.Errorf("cursor on row %d returned %v, want %v", named, got, want)
		}
	}

	child := continueWith(t, st, id, len(order))
	for limit := 1; limit <= len(order); limit++ {
		walked := walkBack(t, st, child, sessions.Read{View: sessions.Display, Limit: limitOf(limit), Latest: true, Lineage: true})
		if got := messageUIDList(walked); !slices.Equal(got, messageUIDList(display)) {
			t.Errorf("limit=%d lineage pages returned %v, want %v", limit, got, messageUIDList(display))
		}
		if got := pageTexts(walked); !slices.Equal(got, pageTexts(display)) {
			t.Errorf("limit=%d lineage pages returned %q, want %q", limit, got, pageTexts(display))
		}
	}
}

// In-place compaction mid-scroll preserves exact cursor boundaries without shifting or duplicating older messages
// (upstream test_transcript_cursor_paging_contract.py test_in_place_compaction_mid_scroll_keeps_cursor_boundary_exact).
func TestPageAcrossACompactionMidScroll(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	if err := st.Append(t.Context(), id, numbered("turn", 0, 12)...); err != nil {
		t.Fatal(err)
	}
	read := sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true}
	first := readPage(t, st, id, read)
	if got := pageTexts(first.Messages); !slices.Equal(got, numberedTexts("turn", 8, 12)) || first.Next == nil {
		t.Fatalf("newest page = %q, Next=%v", got, first.Next)
	}
	compactShortened(t, st, id, "summary of the turns", "[short]")
	read.Before = first.Next
	all := append(walkBack(t, st, id, read), first.Messages...)
	display := shownMessages(t, st, id)
	if got := messageUIDList(all); !slices.Equal(got, messageUIDList(display)) {
		t.Errorf("walked pages = %v, display = %v", got, messageUIDList(display))
	}
	if got := pageTexts(all); !slices.Equal(got, numberedTexts("turn", 0, 12)) {
		t.Errorf("walked pages = %q", got)
	}
	again := readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true})
	if got := messageUIDList(again.Messages); !slices.Equal(got, messageUIDList(first.Messages)) {
		t.Errorf("newest page after compaction = %v, before = %v", got, messageUIDList(first.Messages))
	}
}

// Compression lineage pages deduplicate messages at their original slots across mid-scroll rotations, support negative
// slice bounds, and match across Display, Model, and All views
// (upstream test_transcript_cursor_paging_contract.py rotation mid-scroll and three-segment walk).
func TestPageAcrossTheLineage(t *testing.T) {
	t.Parallel()
	t.Run("a continuation in the middle of a walk", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		first := ownedTestSession(t, st)
		if err := st.Append(ctx, first, numbered("s1", 0, 10)...); err != nil {
			t.Fatal(err)
		}
		read := sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true}
		p1 := readPage(t, st, first, read)
		if got := pageTexts(p1.Messages); !slices.Equal(got, numberedTexts("s1", 6, 10)) || p1.Next == nil {
			t.Fatalf("newest page = %q, Next=%v", got, p1.Next)
		}
		second := continueWith(t, st, first, 2, numbered("s2", 0, 4)...)
		read.Before = p1.Next
		p2 := readPage(t, st, second, read)
		if got := pageTexts(p2.Messages); !slices.Equal(got, numberedTexts("s1", 2, 6)) || !p2.More || p2.Next == nil {
			t.Fatalf("page before cursor = %q, More=%v, Next=%v", got, p2.More, p2.Next)
		}
		read.Before = p2.Next
		p3 := readPage(t, st, second, read)
		if got := pageTexts(p3.Messages); !slices.Equal(got, numberedTexts("s1", 0, 2)) || p3.More || p3.Next != nil {
			t.Errorf("oldest page = %q, More=%v, Next=%v", got, p3.More, p3.Next)
		}
		newest := readPage(t, st, second, sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true})
		if got := pageTexts(newest.Messages); !slices.Equal(got, numberedTexts("s2", 0, 4)) || !newest.More {
			t.Errorf("newest lineage page = %q, More=%v", got, newest.More)
		}
		full := readPage(t, st, second, sessions.Read{View: sessions.Display, Lineage: true})
		if got, want := pageTexts(full.Messages), append(numberedTexts("s1", 0, 10), numberedTexts("s2", 0, 4)...); !slices.Equal(got, want) ||
			full.More {
			t.Errorf("full lineage = %q, want %q", got, want)
		}
		single := readPage(t, st, second, sessions.Read{View: sessions.Display})
		if got, want := pageTexts(single.Messages), append(numberedTexts("s1", 8, 10), numberedTexts("s2", 0, 4)...); !slices.Equal(got, want) {
			t.Errorf("single continuation = %q, want %q", got, want)
		}
		other := ownedTestSession(t, st)
		_, err := st.Page(ctx, other, sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true, Before: p1.Next})
		refusedAt(t, err, "before")
		earliest := full.Messages[0].GetId()
		if got, err := st.Expand(ctx, second, earliest, true); err != nil || got.GetText() != "s1-0" {
			t.Errorf("expanding earlier message over lineage = %v (%v)", got, err)
		}
		if got, err := st.Expand(ctx, second, earliest, false); err != nil || got != nil {
			t.Errorf("expanding earlier message without lineage = %v (%v), want nil", got, err)
		}
	})
	t.Run("three sessions", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		a := ownedTestSession(t, st)
		if err := st.Append(ctx, a, numbered("seg1", 0, 6)...); err != nil {
			t.Fatal(err)
		}
		b := continueWith(t, st, a, 2, numbered("seg2", 0, 5)...)
		third := numbered("seg3", 0, 5)
		c := continueWith(t, st, b, 2, third...)
		want := slices.Concat(numberedTexts("seg1", 0, 6), numberedTexts("seg2", 0, 5), numberedTexts("seg3", 0, 5))
		if got := pageTexts(readPage(t, st, c, sessions.Read{View: sessions.Display, Lineage: true}).Messages); !slices.Equal(got, want) {
			t.Fatalf("lineage = %q, want %q", got, want)
		}
		var chunks [][]string
		read := sessions.Read{View: sessions.Display, Limit: limitOf(4), Latest: true, Lineage: true}
		tip := c
		for step := 0; ; step++ {
			if step > len(want) {
				t.Fatal("cursor walk did not terminate")
			}
			page := readPage(t, st, tip, read)
			chunks = append(chunks, pageTexts(page.Messages))
			if !page.More {
				if page.Next != nil {
					t.Errorf("last page returned unexpected cursor %+v", *page.Next)
				}
				break
			}
			read.Before = page.Next
			if step == 0 {
				tip = continueWith(t, st, c, 2, plainMessage(sessionsv1.Role_ROLE_USER, "seg4-live"))
			}
		}
		var walked []string
		for i := len(chunks) - 1; i >= 0; i-- {
			walked = append(walked, chunks[i]...)
		}
		if !slices.Equal(walked, want) {
			t.Errorf("walked pages = %q, want %q", walked, want)
		}
		negative := readPage(t, st, c, sessions.Read{View: sessions.Display, Limit: limitOf(-1), Latest: true, Lineage: true})
		if got := pageTexts(negative.Messages); !slices.Equal(got, want[1:]) || negative.More {
			t.Errorf("negative limit = %q (More=%v), want %q", got, negative.More, want[1:])
		}
		before := readPage(t, st, c, sessions.Read{View: sessions.Display, Limit: limitOf(3), Offset: -1, Latest: true, Lineage: true})
		if got := pageTexts(before.Messages); !slices.Equal(got, want[:1]) || before.More {
			t.Errorf("negative offset = %q (More=%v), want %q", got, before.More, want[:1])
		}
		for _, view := range []sessions.View{sessions.Model, sessions.All} {
			if got := pageTexts(readPage(t, st, c, sessions.Read{View: view, Lineage: true}).Messages); !slices.Equal(got, want) {
				t.Errorf("%s lineage view = %q, want %q", view.Word(), got, want)
			}
		}
		// Withdrawing a message in the last session hides it from Display and Model views while All still returns it.
		withdrawRow(t, st, third[4].GetId())
		for view, expected := range map[sessions.View][]string{sessions.Display: want[:15], sessions.Model: want[:15], sessions.All: want} {
			if got := pageTexts(readPage(t, st, c, sessions.Read{View: view, Lineage: true}).Messages); !slices.Equal(got, expected) {
				t.Errorf("post-rewind %s lineage view = %q, want %q", view.Word(), got, expected)
			}
		}
	})
}

// Model view pages active rows and All view pages every row by ID, supporting After cursors and negative offsets.
func TestPagePlainViewsByID(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	rows := numbered("row", 0, 8)
	if err := st.Append(t.Context(), id, rows...); err != nil {
		t.Fatal(err)
	}
	withdrawRow(t, st, rows[5].GetId())
	active := []string{"row-0", "row-1", "row-2", "row-3", "row-4", "row-6", "row-7"}
	for view, want := range map[sessions.View][]string{sessions.Model: active, sessions.All: numberedTexts("row", 0, 8), sessions.Display: active} {
		page := readPage(t, st, id, sessions.Read{View: view})
		if got := pageTexts(page.Messages); !slices.Equal(got, want) || page.More || page.Next != nil {
			t.Errorf("%s view = %q, More=%v, want %q", view.Word(), got, page.More, want)
		}
	}
	after := readPage(t, st, id, sessions.Read{View: sessions.Model, After: rows[2].GetId(), Limit: limitOf(2)})
	if got := pageTexts(after.Messages); !slices.Equal(got, []string{"row-3", "row-4"}) || !after.More || after.Next != nil {
		t.Errorf("page after row-2 = %q, More=%v, Next=%v", got, after.More, after.Next)
	}
	read := sessions.Read{View: sessions.Model, Limit: limitOf(3), Latest: true}
	latest := readPage(t, st, id, read)
	if got := pageTexts(latest.Messages); !slices.Equal(got, []string{"row-4", "row-6", "row-7"}) || !latest.More || latest.Next == nil {
		t.Fatalf("newest page = %q, More=%v, Next=%v", got, latest.More, latest.Next)
	}
	if next := *latest.Next; next != sessions.CursorFor(rows[4].GetId(), rows[4].GetId(), sessions.Model, id) {
		t.Errorf("cursor = %+v, want row-4 ID twice in Model view", next)
	}
	read.Before = latest.Next
	older := readPage(t, st, id, read)
	if got := pageTexts(older.Messages); !slices.Equal(got, []string{"row-1", "row-2", "row-3"}) || !older.More {
		t.Errorf("page before cursor = %q, More=%v", got, older.More)
	}
	read.Before = older.Next
	oldest := readPage(t, st, id, read)
	if got := pageTexts(oldest.Messages); !slices.Equal(got, []string{"row-0"}) || oldest.More || oldest.Next != nil {
		t.Errorf("oldest page = %q, More=%v, Next=%v", got, oldest.More, oldest.Next)
	}
	negative := readPage(t, st, id, sessions.Read{View: sessions.All, Limit: limitOf(2), Offset: -3})
	if got := pageTexts(negative.Messages); !slices.Equal(got, []string{"row-0", "row-1"}) || negative.More {
		t.Errorf("negative offset = %q, More=%v", got, negative.More)
	}
}

// Every page and Expand call includes message reactions in insertion order.
func TestPageCarriesReactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, reply := plainMessage(sessionsv1.Role_ROLE_USER, "hello"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "hi")
	if err := st.Append(ctx, id, ask, reply); err != nil {
		t.Fatal(err)
	}
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at, seen) VALUES (?, ?, 'user', ?, 100, 1),
			(?, ?, 'scribe', ?, 200, 0)`, reply.GetId(), id, "👍", reply.GetId(), id, "🎉")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	check := func(step string, with, plain *sessionsv1.Message) {
		t.Helper()
		got := with.GetReactions()
		if len(got) != 2 || got[0].GetEmoji() != "👍" || got[0].GetAuthor() != "user" || !got[0].GetSeen() || got[0].GetAt().AsTime().Unix() != 100 ||
			got[1].GetEmoji() != "🎉" || got[1].GetAuthor() != "scribe" || got[1].GetSeen() {
			t.Errorf("%s reactions = %v", step, got)
		}
		if plain != nil && len(plain.GetReactions()) != 0 {
			t.Errorf("%s unexpected reactions %v on message without reactions", step, plain.GetReactions())
		}
	}
	for _, read := range []sessions.Read{{View: sessions.Display}, {View: sessions.Model}, {View: sessions.Display, Limit: limitOf(5), Latest: true,
		Lineage: true, Previews: &sessions.Previews{Chars: 10}}} {
		page := readPage(t, st, id, read)
		if len(page.Messages) != 2 {
			t.Fatalf("%s view returned %d messages", read.View.Word(), len(page.Messages))
		}
		check("the "+read.View.Word()+" view", page.Messages[1], page.Messages[0])
	}
	expanded, err := st.Expand(ctx, id, reply.GetId(), false)
	if err != nil || expanded == nil {
		t.Fatalf("expanded reply = %v (%v)", expanded, err)
	}
	check("the expanded reply", expanded, nil)
}

// turnCall describes a tool call and its result text.
type turnCall struct {
	id, tool, arguments, result string
}

// toolTurn builds a user prompt, assistant reply calling calls, and corresponding tool result messages.
func toolTurn(prompt string, calls ...turnCall) []*sessionsv1.Message {
	reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}
	out := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, prompt), reply}
	for _, c := range calls {
		reply.ToolCalls = append(reply.ToolCalls, &sessionsv1.ToolCall{Id: c.id, Name: c.tool, Arguments: cmp.Or(c.arguments, "{}")})
		out = append(out, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: c.result, ToolCallId: c.id, ToolName: c.tool})
	}
	return out
}

// resultsByCall indexes tool messages by ToolCallId.
func resultsByCall(list []*sessionsv1.Message) map[string]*sessionsv1.Message {
	out := map[string]*sessionsv1.Message{}
	for _, m := range list {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			out[m.GetToolCallId()] = m
		}
	}
	return out
}

// toolPreviews configures 2048-character previews matching standard tool plugin definitions.
func toolPreviews() *sessions.Previews {
	return &sessions.Previews{
		Chars:    2048,
		Whole:    []string{"patch", "write_file", "clarify", "todo_list", "message_agent"},
		Long:     []string{"terminal", "execute_code", "read_file", "search_files", "web_extract", "browser_snapshot", "skill_view"},
		Commands: []string{"terminal"},
		Envelopes: []sessions.Envelope{
			{Tools: []string{"terminal", "execute_code"}, Bodies: []string{"output", "stdout", "stderr"},
				Scalars: []string{"exit_code", "success", "ok", "status", "duration_s", "duration_seconds"}},
			{Tools: []string{"read_file"}, Bodies: []string{"content"}, Scalars: []string{"total_lines", "file_size", "path", "truncated", "next_offset",
				"is_binary"}},
			{Tools: []string{"search_files"}, Bodies: []string{"matches_text"}, Scalars: []string{"total_count", "count", "truncated"}},
			{Tools: []string{"browser_snapshot"}, Bodies: []string{"snapshot"}, Scalars: []string{"url", "title", "truncated", "count", "total_count"}},
		},
	}
}

// jsonText marshals value as JSON text.
func jsonText(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// sameJSON reports whether two strings decode to equal JSON values.
func sameJSON(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

// rawCut returns the first 2048 characters of text.
func rawCut(text string) string {
	runes := []rune(text)
	return string(runes[:min(len(runes), 2048)])
}

// Previews truncate long tool outputs in the store with original byte/rune counts, while envelopes preserve keys while truncating values
// and cards/media/deliveries stay complete. Expand returns full untruncated text (upstream test_session_tool_output_previews.py).
func TestPagePreviewsCutLongToolResults(t *testing.T) {
	t.Parallel()
	user, agent := sessionsv1.Role_ROLE_USER, sessionsv1.Role_ROLE_ASSISTANT
	delivery := jsonText(t, map[string]any{"command": `agents -p scribe chat -q "Message from robot: hi"`})

	t.Run("long results are cut with the size of their text", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id := ownedTestSession(t, st)
		bigTerminal := jsonText(t, map[string]any{"output": strings.Repeat("T", 12000) + "END_MARKER", "exit_code": 1, "error": nil})
		bigRead := jsonText(t, map[string]any{"content": "1|" + strings.Repeat("R", 12000) + "END_READ", "total_lines": 900, "file_size": 12050})
		bigPlain := strings.Repeat("P", 10000) + "END_PLAIN"
		shortTerminal := jsonText(t, map[string]any{"output": "short ok", "exit_code": 0})
		bigUser, bigReply := strings.Repeat("U", 6000), strings.Repeat("A", 6000)
		turn := toolTurn(bigUser, turnCall{"c-term", "terminal", `{"command":"pytest"}`, bigTerminal},
			turnCall{"c-read", "read_file", `{"path":"a.py"}`, bigRead}, turnCall{"c-plain", "web_extract", `{"urls":["https://example.com"]}`, bigPlain},
			turnCall{"c-short", "terminal", `{"command":"echo hi"}`, shortTerminal})
		if err := st.Append(ctx, id, append(turn, plainMessage(agent, bigReply))...); err != nil {
			t.Fatal(err)
		}
		whole := readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(120), Latest: true})
		for _, m := range whole.Messages {
			if m.GetTruncated() || m.GetContentBytes() != 0 || m.GetContentChars() != 0 || m.GetVersion() == "" {
				t.Errorf("read without previews marked row %d Truncated=%v, ContentBytes=%d, Version=%q", m.GetId(), m.GetTruncated(),
					m.GetContentBytes(), m.GetVersion())
			}
		}
		if got := resultsByCall(whole.Messages)["c-term"].GetText(); got != bigTerminal {
			t.Errorf("read without previews truncated terminal output to %d characters", len(got))
		}
		for _, view := range []sessions.View{sessions.Display, sessions.Model} {
			page := readPage(t, st, id, sessions.Read{View: view, Limit: limitOf(120), Latest: true, Previews: toolPreviews()})
			results := resultsByCall(page.Messages)
			term := results["c-term"]
			var parsed map[string]any
			if !term.GetTruncated() || term.GetContentBytes() != int64(len(bigTerminal)) || term.GetContentChars() != int64(utf8.RuneCountInString(bigTerminal)) ||
				term.GetVersion() != "" || json.Unmarshal([]byte(term.GetText()), &parsed) != nil {
				t.Fatalf("%s view terminal result = %.80q, Truncated=%v, bytes=%d, chars=%d, version=%q",
					view.Word(), term.GetText(), term.GetTruncated(), term.GetContentBytes(), term.GetContentChars(), term.GetVersion())
			}
			if parsed["exit_code"] != float64(1) || parsed["output"] != strings.Repeat("T", 2048) || len(parsed) != 2 {
				t.Errorf("%s view terminal envelope keys = %v", view.Word(), slices.Sorted(maps.Keys(parsed)))
			}
			read := results["c-read"]
			parsed = nil
			if !read.GetTruncated() || read.GetContentBytes() != int64(len(bigRead)) || json.Unmarshal([]byte(read.GetText()), &parsed) != nil ||
				parsed["content"] != "1|"+strings.Repeat("R", 2046) || parsed["total_lines"] != float64(900) || parsed["file_size"] != float64(12050) ||
				len(parsed) != 3 {
				t.Errorf("%s view file result = %.80q", view.Word(), read.GetText())
			}
			if plain := results["c-plain"]; !plain.GetTruncated() || plain.GetText() != strings.Repeat("P", 2048) ||
				plain.GetContentBytes() != int64(len(bigPlain)) {
				t.Errorf("%s view plain result = %.80q, Truncated=%v", view.Word(), plain.GetText(), plain.GetTruncated())
			}
			if short := results["c-short"]; short.GetTruncated() || short.GetText() != shortTerminal || short.GetVersion() == "" {
				t.Errorf("%s view short result = %q, Truncated=%v", view.Word(), short.GetText(), short.GetTruncated())
			}
			if first, last := page.Messages[0], page.Messages[len(page.Messages)-1]; first.GetText() != bigUser || last.GetText() != bigReply ||
				first.GetTruncated() || last.GetTruncated() {
				t.Errorf("%s view truncated prompt or reply", view.Word())
			}
		}
	})

	t.Run("cards, media and deliveries stay untruncated", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id := ownedTestSession(t, st)
		pad := strings.Repeat("X", 4000)
		cards := []turnCall{
			{"c-patch", "patch", `{"path":"b.py"}`, jsonText(t, map[string]any{"path": "b.py", "diff": "+" + pad})},
			{"c-write", "write_file", `{"path":"c.py"}`, jsonText(t, map[string]any{"path": "c.py", "inline_diff": "+" + pad})},
			{"c-clarify", "clarify", "", jsonText(t, map[string]any{"outcome": "submitted", "responses": []any{map[string]any{"question": "Q?",
				"user_response": pad}}})},
			{"c-todo", "todo_list", "", jsonText(t, map[string]any{"todos": []any{map[string]any{"id": "2", "content": pad, "status": "in_progress"}}})},
			{"c-agent", "message_agent", `{"target":"scribe"}`, jsonText(t, map[string]any{"ok": true, "reply": pad})},
		}
		kept := []turnCall{
			{"c-delivery", "terminal", delivery, jsonText(t, map[string]any{"output": "Reply body " + pad + "\nsession_id: s-2", "exit_code": 0})},
			{"c-media", "sfx_make", `{"prompt":"boom"}`, jsonText(t, map[string]any{"path": "/tmp/boom.wav", "note": "MEDIA:/tmp/boom.wav " + pad})},
		}
		turn := toolTurn("exercise cards", slices.Concat(cards, kept)...)
		nameless := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: jsonText(t, map[string]any{"success": true, "diff": "+" + pad}),
			ToolCallId: "c-nameless"}
		parts := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: strings.Repeat("V", 6000), ToolCallId: "c-parts", ToolName: "terminal",
			Media: []*sessionsv1.Media{{MimeType: "image/png", Data: []byte("png")}}}
		turn[1].ToolCalls = append(turn[1].ToolCalls, &sessionsv1.ToolCall{Id: "c-nameless", Name: "patch", Arguments: "{}"},
			&sessionsv1.ToolCall{Id: "c-parts", Name: "terminal", Arguments: "{}"})
		if err := st.Append(ctx, id, append(turn, nameless, parts)...); err != nil {
			t.Fatal(err)
		}
		always := []turnCall{kept[1], {id: "c-nameless", result: nameless.GetText()}, {id: "c-parts", result: parts.GetText()}}
		for _, previews := range []*sessions.Previews{toolPreviews(), {Chars: 2048}} {
			results := resultsByCall(readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(120), Latest: true,
				Previews: previews}).Messages)
			for _, c := range always {
				if m := results[c.id]; m.GetText() != c.result || m.GetTruncated() || m.GetVersion() == "" {
					t.Errorf("with cards %v result %s = %.60q, Truncated=%v", previews.Whole, c.id, m.GetText(), m.GetTruncated())
				}
			}
			// Deliveries remain untruncated only when previews.Commands includes the tool name.
			if m := results["c-delivery"]; m.GetTruncated() != (len(previews.Commands) == 0) ||
				!m.GetTruncated() && (m.GetText() != kept[0].result || m.GetVersion() == "") {
				t.Errorf("with command tools %v delivery = %.60q, Truncated=%v", previews.Commands, m.GetText(),
					m.GetTruncated())
			}
			if media := results["c-parts"].GetMedia(); len(media) != 1 || media[0].GetMimeType() != "image/png" {
				t.Errorf("result media = %v", media)
			}
			// Cards remain untruncated only when previews.Whole includes the tool name.
			for _, c := range cards {
				if m := results[c.id]; m.GetTruncated() != (len(previews.Whole) == 0) {
					t.Errorf("with cards %v result %s Truncated=%v", previews.Whole, c.id, m.GetTruncated())
				}
			}
		}
	})

	t.Run("results preserved untruncated for media are found by their turn", func(t *testing.T) {
		for _, gap := range []string{"another chat", "same turn"} {
			t.Run(gap, func(t *testing.T) {
				ctx := t.Context()
				st, _ := openTestStore(t, t.TempDir())
				id, busy := ownedTestSession(t, st), ownedTestSession(t, st)
				gapRows := func(count int) []*sessionsv1.Message {
					if gap == "another chat" {
						if err := st.Append(ctx, busy, numbered("other", 0, count)...); err != nil {
							t.Fatal(err)
						}
						return nil
					}
					var out []*sessionsv1.Message
					for i := range count {
						out = append(out, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "{}", ToolCallId: fmt.Sprintf("c-f%d", i),
							ToolName: "todo_list"})
					}
					return out
				}
				pad := strings.Repeat("W", 5000)
				delivered := jsonText(t, map[string]any{"output": "Reply body " + pad + "\nsession_id: s-2", "exit_code": 0})
				plugin := jsonText(t, map[string]any{"path": "/tmp/synth.wav", "waveform": slices.Repeat([]int{1}, 2000)})
				late := jsonText(t, map[string]any{"path": "/tmp/late.wav", "waveform": slices.Repeat([]int{2}, 2000)})
				asking := &sessionsv1.Message{Role: agent, ToolCalls: []*sessionsv1.ToolCall{{Id: "c-deliver", Name: "terminal", Arguments: delivery},
					{Id: "c-plug", Name: "mcp_generate", Arguments: `{"prompt":"cube"}`}}}
				if err := st.Append(ctx, id, plainMessage(user, "ask scribe, then render"), asking); err != nil {
					t.Fatal(err)
				}
				results := append(gapRows(70), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: delivered, ToolCallId: "c-deliver",
					ToolName: "terminal"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: plugin, ToolCallId: "c-plug", ToolName: "mcp_generate"})
				if err := st.Append(ctx, id, results...); err != nil {
					t.Fatal(err)
				}
				rest := append(gapRows(20), plainMessage(agent, "Rendered your audio:\nMEDIA:/tmp/synth.wav"), plainMessage(user, "render another"))
				rest = append(rest, toolTurn("", turnCall{"c-late", "mcp_generate", `{"prompt":"ball"}`, late})[1:]...)
				rest = append(rest, plainMessage(user, "and attach it"), plainMessage(agent, "MEDIA:/tmp/late.wav"))
				if err := st.Append(ctx, id, rest...); err != nil {
					t.Fatal(err)
				}
				page := readPage(t, st, id, sessions.Read{View: sessions.Model, Limit: limitOf(500), Latest: true, Previews: toolPreviews()})
				found := resultsByCall(page.Messages)
				if m := found["c-deliver"]; m.GetText() != delivered || m.GetTruncated() {
					t.Errorf("delivery result Truncated=%v", m.GetTruncated())
				}
				if m := found["c-plug"]; m.GetText() != plugin || m.GetTruncated() {
					t.Errorf("media-turn result Truncated=%v", m.GetTruncated())
				}
				if m := found["c-late"]; !m.GetTruncated() {
					t.Error("result with media in a later turn was not truncated")
				}
			})
		}
	})

	t.Run("a delivery retains only its own result untruncated", func(t *testing.T) {
		for _, c := range []struct{ call, result, other string }{
			{"c-deliver", "c-deliver", "c-ls"},
			{"call_10", "call_10", "call_1"},
			{"call_9|fc_9", "call_9", "call_90"},
			{"call_7", "call_7|fc_7", "call_77"},
			{"call_ABC|fc_123", "fc_123", "call_AB"},
			{"call_3|", "call_3", "ls_3|"},
		} {
			t.Run(c.call, func(t *testing.T) {
				ctx := t.Context()
				st, _ := openTestStore(t, t.TempDir())
				id := ownedTestSession(t, st)
				reply := jsonText(t, map[string]any{"output": "Reply " + strings.Repeat("R", 5000) + "\nsession_id: s-2", "exit_code": 0})
				listing := jsonText(t, map[string]any{"output": strings.Repeat("L", 5000), "exit_code": 0})
				asking := &sessionsv1.Message{Role: agent, ToolCalls: []*sessionsv1.ToolCall{{Id: c.call, Name: "terminal", Arguments: delivery},
					{Id: c.other, Name: "terminal", Arguments: `{"command":"ls -R"}`}}}
				if err := st.Append(ctx, id, plainMessage(user, "ask scribe and list files"), asking,
					&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: reply, ToolCallId: c.result, ToolName: "terminal"},
					&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: listing, ToolCallId: c.other, ToolName: "terminal"}); err != nil {
					t.Fatal(err)
				}
				found := resultsByCall(readPage(t, st, id, sessions.Read{View: sessions.Model, Limit: limitOf(120), Latest: true,
					Previews: toolPreviews()}).Messages)
				if m := found[c.result]; m.GetText() != reply || m.GetTruncated() {
					t.Errorf("delivery result Truncated=%v", m.GetTruncated())
				}
				if m := found[c.other]; !m.GetTruncated() {
					t.Errorf("adjacent call result was not truncated")
				}
			})
		}
	})

	// Previews.Commands controls which tools preserve deliveries without truncation.
	t.Run("only a tool that runs commands delivers", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id := ownedTestSession(t, st)
		reply := jsonText(t, map[string]any{"output": "Reply " + strings.Repeat("R", 5000) + "\nsession_id: s-2", "exit_code": 0})
		asking := &sessionsv1.Message{Role: agent, ToolCalls: []*sessionsv1.ToolCall{{Id: "c-shell", Name: "terminal", Arguments: delivery},
			{Id: "c-script", Name: "execute_code", Arguments: delivery}}}
		if err := st.Append(ctx, id, plainMessage(user, "ask scribe twice"), asking,
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: reply, ToolCallId: "c-shell", ToolName: "terminal"},
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: reply, ToolCallId: "c-script", ToolName: "execute_code"}); err != nil {
			t.Fatal(err)
		}
		for _, commands := range [][]string{{"terminal"}, {"execute_code"}, nil} {
			previews := toolPreviews()
			previews.Commands = commands
			found := resultsByCall(readPage(t, st, id, sessions.Read{View: sessions.Model, Limit: limitOf(120), Latest: true,
				Previews: previews}).Messages)
			for _, call := range []struct{ id, tool string }{{"c-shell", "terminal"}, {"c-script", "execute_code"}} {
				whole := slices.Contains(commands, call.tool)
				if m := found[call.id]; m.GetTruncated() == whole || whole && m.GetText() != reply {
					t.Errorf("with command tools %v delivery by %s = %.60q, Truncated=%v", commands, call.tool, m.GetText(),
						m.GetTruncated())
				}
			}
		}
	})

	t.Run("envelopes preserve their keys", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id := ownedTestSession(t, st)
		long := strings.Repeat("L", 6000)
		newline := "\n" + jsonText(t, map[string]any{"output": long, "exit_code": 0})
		noText := jsonText(t, map[string]any{"content": slices.Repeat([]string{"line"}, 1500), "path": "b.py"})
		web := jsonText(t, map[string]any{"url": "https://x", "title": "T", "content": long})
		skill := jsonText(t, map[string]any{"text": long, "success": true})
		wide := strings.Repeat("é", 3000)
		cases := []struct {
			id, tool, text string
			// want stores the expected JSON payload or exact text when exact is true.
			want  string
			exact bool
		}{
			{"c-term-extra", "terminal", jsonText(t, map[string]any{"output": long, "exit_code": 0, "command": "ls -R", "path": "/r"}),
				jsonText(t, map[string]any{"output": long[:2048], "exit_code": 0}), false},
			{"c-term-std", "terminal", jsonText(t, map[string]any{"stdout": long, "stderr": long, "exit_code": 1}),
				`{"stdout":"` + long[:1024] + `","stderr":"` + long[:1024] + `","exit_code":1}`, true},
			{"c-term-stdout", "terminal", jsonText(t, map[string]any{"stdout": long, "stderr": nil, "exit_code": 0}),
				jsonText(t, map[string]any{"stdout": long[:2048], "exit_code": 0}), false},
			{"c-term-short-body", "terminal", jsonText(t, map[string]any{"output": "ok", "data": long, "exit_code": 0}),
				jsonText(t, map[string]any{"output": "ok", "exit_code": 0}), false},
			{"c-term-scalars", "terminal", jsonText(t, map[string]any{"output": long, "success": true, "ok": false, "status": strings.Repeat("S", 300),
				"duration_s": 1.5, "error": strings.Repeat("E", 3000)}), jsonText(t, map[string]any{"output": long[:2048], "success": true, "ok": false,
				"status": strings.Repeat("S", 256), "duration_s": 1.5, "error": strings.Repeat("E", 2048)}), false},
			{"c-term-newline", "terminal", newline, rawCut(newline), true},
			{"c-code-text", "execute_code", long, long[:2048], true},
			{"c-read", "read_file", jsonText(t, map[string]any{"content": long, "total_lines": 9, "path": "a.py", "url": "u"}),
				jsonText(t, map[string]any{"content": long[:2048], "total_lines": 9, "path": "a.py"}), false},
			{"c-read-no-text", "read_file", noText, rawCut(noText), true},
			{"c-search", "search_files", jsonText(t, map[string]any{"matches_text": long, "total_count": 3, "path": "src"}),
				jsonText(t, map[string]any{"matches_text": long[:2048], "total_count": 3}), false},
			{"c-snap", "browser_snapshot", jsonText(t, map[string]any{"snapshot": long, "url": "https://x", "title": "T"}),
				jsonText(t, map[string]any{"snapshot": long[:2048], "url": "https://x", "title": "T"}), false},
			{"c-web", "web_extract", web, rawCut(web), true},
			{"c-skill", "skill_view", skill, rawCut(skill), true},
			{"c-wide", "web_extract", wide, rawCut(wide), true},
		}
		var calls []turnCall
		for _, c := range cases {
			calls = append(calls, turnCall{id: c.id, tool: c.tool, result: c.text})
		}
		if err := st.Append(ctx, id, toolTurn("envelopes", calls...)...); err != nil {
			t.Fatal(err)
		}
		results := resultsByCall(readPage(t, st, id, sessions.Read{View: sessions.Model, Limit: limitOf(120), Latest: true,
			Previews: toolPreviews()}).Messages)
		for _, c := range cases {
			m := results[c.id]
			if !m.GetTruncated() || m.GetContentBytes() != int64(len(c.text)) || m.GetContentChars() != int64(utf8.RuneCountInString(c.text)) {
				t.Errorf("%s Truncated=%v with %d bytes and %d chars, want %d and %d", c.id, m.GetTruncated(), m.GetContentBytes(),
					m.GetContentChars(), len(c.text), utf8.RuneCountInString(c.text))
			}
			if c.exact && m.GetText() != c.want || !c.exact && !sameJSON(m.GetText(), c.want) {
				t.Errorf("%s = %.120q, want %.120q", c.id, m.GetText(), c.want)
			}
		}
	})

	t.Run("expanding a cut result reads the full text", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id, other := ownedTestSession(t, st), ownedTestSession(t, st)
		full := jsonText(t, map[string]any{"output": strings.Repeat("H", 10000) + "TAIL_SENTINEL", "exit_code": 0})
		turn := toolTurn("run", turnCall{"c-1", "terminal", `{"command":"ls"}`, full})
		rewound := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "rewound secret", ToolCallId: "c-rewound", ToolName: "terminal"}
		hidden := &sessionsv1.Message{Role: user, Text: "for the model only", ModelOnly: true}
		if err := st.Append(ctx, id, append(turn, rewound, hidden)...); err != nil {
			t.Fatal(err)
		}
		foreign := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "foreign secret", ToolCallId: "c-other", ToolName: "terminal"}
		if err := st.Append(ctx, other, plainMessage(user, "other"), foreign); err != nil {
			t.Fatal(err)
		}
		withdrawRow(t, st, rewound.GetId())
		cut := resultsByCall(readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(120), Latest: true,
			Previews: toolPreviews()}).Messages)["c-1"]
		if !cut.GetTruncated() || strings.Contains(cut.GetText(), "TAIL_SENTINEL") {
			t.Fatalf("page terminal result = %.80q, Truncated=%v", cut.GetText(), cut.GetTruncated())
		}
		model, err := st.Messages(ctx, id, sessions.Model)
		if err != nil {
			t.Fatal(err)
		}
		stored := messageWithUID(model, turn[2].GetUid())
		for _, lineage := range []bool{true, false} {
			expanded, err := st.Expand(ctx, id, cut.GetId(), lineage)
			if err != nil || expanded.GetText() != full || expanded.GetTruncated() || expanded.GetVersion() == "" ||
				expanded.GetVersion() != stored.GetVersion() {
				t.Errorf("Expand = %.80q (%v), Truncated=%v, version=%q, want full text with version %q",
					expanded.GetText(), err, expanded.GetTruncated(), expanded.GetVersion(), stored.GetVersion())
			}
		}
		for _, missing := range []int64{rewound.GetId(), foreign.GetId(), hidden.GetId(), 9999999} {
			if got, err := st.Expand(ctx, id, missing, true); err != nil || got != nil {
				t.Errorf("Expand(%d) = %v (%v), want nil", missing, got, err)
			}
		}
		if got, err := st.Expand(ctx, "", cut.GetId(), true); err != nil || got != nil {
			t.Errorf("Expand without session = %v (%v)", got, err)
		}
		if got, err := st.Expand(ctx, id, 0, false); err != nil || got != nil {
			t.Errorf("Expand(0) = %v (%v)", got, err)
		}
		if got, err := st.Expand(ctx, "absent", cut.GetId(), true); err != nil || got != nil {
			t.Errorf("Expand on missing session = %v (%v)", got, err)
		}
	})

	t.Run("a lineage cuts the results of every session and expands an earlier one", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		parent := ownedTestSession(t, st)
		pad := strings.Repeat("M", 5000)
		ancestor := jsonText(t, map[string]any{"output": "ANCESTOR_" + pad + "_END", "exit_code": 0})
		plugin := jsonText(t, map[string]any{"path": "/tmp/synth.wav", "waveform": slices.Repeat([]int{1}, 2000)})
		turn := toolTurn("segment 1", turnCall{"c-anc", "terminal", `{"command":"ls"}`, ancestor}, turnCall{"c-plug", "mcp_generate",
			`{"prompt":"cube"}`, plugin})
		if err := st.Append(ctx, parent, append(turn, plainMessage(agent, "Rendered your audio:\nMEDIA:/tmp/synth.wav"))...); err != nil {
			t.Fatal(err)
		}
		childTerm := jsonText(t, map[string]any{"output": "CHILD_" + pad + "_END", "exit_code": 0})
		child := continueWith(t, st, parent, 1, plainMessage(user, "segment 2"), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: childTerm,
			ToolCallId: "c-ch", ToolName: "terminal"})
		results := resultsByCall(readPage(t, st, child, sessions.Read{View: sessions.Display, Limit: limitOf(120), Latest: true, Lineage: true,
			Previews: toolPreviews()}).Messages)
		if m := results["c-anc"]; !m.GetTruncated() || !strings.Contains(m.GetText(), "ANCESTOR_") || strings.Contains(m.GetText(), "_END") {
			t.Errorf("earlier session result = %.80q, Truncated=%v", m.GetText(), m.GetTruncated())
		}
		if m := results["c-ch"]; !m.GetTruncated() {
			t.Error("continuation result was not truncated")
		}
		if m := results["c-plug"]; m.GetText() != plugin || m.GetTruncated() {
			t.Errorf("media-turn result Truncated=%v", m.GetTruncated())
		}
		if got, err := st.Expand(ctx, child, turn[2].GetId(), true); err != nil || got.GetText() != ancestor || got.GetTruncated() {
			t.Errorf("Expand over lineage = %.80q (%v)", got.GetText(), err)
		}
		if got, err := st.Expand(ctx, child, turn[2].GetId(), false); err != nil || got != nil {
			t.Errorf("Expand on single continuation = %v (%v)", got, err)
		}
	})

	t.Run("the model view pages back and cuts only the long generic result", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id := ownedTestSession(t, st)
		bigTerm := jsonText(t, map[string]any{"output": strings.Repeat("Q", 6000) + "TAIL_END", "exit_code": 0})
		bigPatch := jsonText(t, map[string]any{"path": "f.py", "inline_diff": "+" + strings.Repeat("P", 4000) + "PATCH_END"})
		turn := toolTurn("old-prompt", turnCall{"c-t", "terminal", `{"command":"ls"}`, bigTerm}, turnCall{"c-p", "patch", `{"path":"f.py"}`, bigPatch})
		list := append(turn, plainMessage(agent, "old-done"))
		for i := range 5 {
			list = append(list, plainMessage(user, fmt.Sprintf("new-%d", i)))
		}
		if err := st.Append(ctx, id, list...); err != nil {
			t.Fatal(err)
		}
		read := sessions.Read{View: sessions.Model, Limit: limitOf(5), Latest: true, Previews: toolPreviews()}
		first := readPage(t, st, id, read)
		if got := pageTexts(first.Messages); !slices.Equal(got, numberedTexts("new", 0, 5)) || !first.More || first.Next == nil {
			t.Fatalf("newest page = %q, More=%v", got, first.More)
		}
		read.Before = first.Next
		second := readPage(t, st, id, read)
		if second.More || second.Next != nil {
			t.Errorf("oldest page More=%v, Next=%v", second.More, second.Next)
		}
		results := resultsByCall(second.Messages)
		if m := results["c-t"]; !m.GetTruncated() || strings.Contains(m.GetText(), "TAIL_END") {
			t.Errorf("terminal result = %.80q, Truncated=%v", m.GetText(), m.GetTruncated())
		}
		if m := results["c-p"]; m.GetTruncated() || !strings.Contains(m.GetText(), "PATCH_END") {
			t.Errorf("patch card Truncated=%v", m.GetTruncated())
		}
	})

	t.Run("a page of long results is a fraction of their size", func(t *testing.T) {
		ctx := t.Context()
		st, _ := openTestStore(t, t.TempDir())
		id := ownedTestSession(t, st)
		var list []*sessionsv1.Message
		for i := range 40 {
			call := turnCall{id: fmt.Sprintf("call-%d", i), tool: "terminal", arguments: fmt.Sprintf(`{"command":"pytest test_%d.py"}`, i),
				result: jsonText(t, map[string]any{"output": strings.Repeat(fmt.Sprintf("test_%d output line\n", i), 1500), "exit_code": 0})}
			if i%2 == 1 {
				call = turnCall{id: fmt.Sprintf("call-%d", i), tool: "read_file", arguments: fmt.Sprintf(`{"path":"src/module_%d.py"}`, i),
					result: jsonText(t, map[string]any{"content": strings.Repeat(fmt.Sprintf("%d|def fn_%d(): return %d\n", i, i, i), 1200),
						"total_lines": 1200})}
			}
			list = append(list, toolTurn(fmt.Sprintf("Step %d: inspect and verify module_%d.py", i, i), call)...)
		}
		if err := st.Append(ctx, id, list...); err != nil {
			t.Fatal(err)
		}
		size := func(previews *sessions.Previews) int {
			n := 0
			for _, m := range readPage(t, st, id, sessions.Read{View: sessions.Display, Limit: limitOf(120), Latest: true, Previews: previews}).Messages {
				n += proto.Size(m)
			}
			return n
		}
		full, cut := size(nil), size(toolPreviews())
		if full <= 1_000_000 || cut >= 250_000 || cut*4 >= full {
			t.Errorf("120-message page size: full=%d bytes, with previews=%d bytes", full, cut)
		}
	})
}
