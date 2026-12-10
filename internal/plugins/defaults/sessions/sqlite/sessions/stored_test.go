package sessions

import (
	"cmp"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// storedSession creates a session from the record, in the default profile and from the app unless the record says otherwise, and returns
// its id
func storedSession(t *testing.T, st *store, record *sessionsv1.Session) string {
	t.Helper()
	if record == nil {
		record = &sessionsv1.Session{}
	}
	record.Profile, record.Source = cmp.Or(record.GetProfile(), "default"), cmp.Or(record.GetSource(), "app")
	created, err := st.Create(t.Context(), record)
	if err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

// storedMessages stores the messages in the session in one write, each in the state its flags give, and sets their ids, uids and times
func storedMessages(t *testing.T, st *store, id string, list ...*sessionsv1.Message) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		for _, m := range list {
			if err := insert(t.Context(), tx, id, m); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// storedExec runs one statement in a write
func storedExec(t *testing.T, st *store, query string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), query, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// storedReaction stores a reaction of the user on the row, the way the reactions table keeps it
func storedReaction(t *testing.T, st *store, session string, row int64, emoji string) {
	t.Helper()
	storedExec(t, st, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at, seen) VALUES (?, ?, 'user', ?, 10, 0)`, row, session,
		emoji)
}

func storedPagedIDs(list []sessions.Paged) []int64 {
	out := make([]int64, len(list))
	for i, paged := range list {
		out[i] = paged.Message.GetId()
	}
	return out
}

func storedPagedTexts(list []sessions.Paged) []string {
	out := make([]string, len(list))
	for i, paged := range list {
		out[i] = paged.Message.GetText()
	}
	return out
}

func storedPagedKeys(list []sessions.Paged) []sessions.PageKey {
	out := make([]sessions.PageKey, len(list))
	for i, paged := range list {
		out[i] = paged.Key
	}
	return out
}

// storedSameKeys returns, for each id, the key that holds the id twice
func storedSameKeys(ids ...int64) []sessions.PageKey {
	out := make([]sessions.PageKey, len(ids))
	for i, id := range ids {
		out[i] = sessions.PageKey{Position: id, Durable: id}
	}
	return out
}

// The shown messages of a lineage join by uid across its segments at the place of the first row stored of them, show the newest live row,
// and leave out a message whose newest row of any kind was taken back; a newer model-only row keeps a message shown. The reactions of the
// rows come with them (upstream display_generations and its drop_removed dedupe)
func TestGenerationsFoldTheLineageByUID(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root, tip := storedSession(t, st, nil), storedSession(t, st, nil)
	ask, answer := plainMessage(sessionsv1.Role_ROLE_USER, "question"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer")
	carried := plainMessage(sessionsv1.Role_ROLE_USER, "carried")
	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "kept", Compacted: true}
	storedMessages(t, st, root, ask, answer, carried, kept)
	copied := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "carried", Uid: carried.GetUid()}
	answerBack := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer", Uid: answer.GetUid(), Removed: true}
	keptBack := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "kept", Uid: kept.GetUid(), Removed: true}
	keptShort := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "kept, shortened", Uid: kept.GetUid(), ModelOnly: true}
	fresh := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "fresh")
	storedMessages(t, st, tip, copied, answerBack, keptBack, keptShort, fresh)
	storedReaction(t, st, tip, copied.GetId(), "+1")

	got, err := st.Generations(ctx, tip, []string{root, tip})
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{ask.GetId(), copied.GetId(), kept.GetId(), fresh.GetId()}; !slices.Equal(storedPagedIDs(got), want) {
		t.Fatalf("the lineage shows the rows %v (%v), want %v", storedPagedIDs(got), storedPagedTexts(got), want)
	}
	if want := storedSameKeys(ask.GetId(), carried.GetId(), kept.GetId(), fresh.GetId()); !slices.Equal(storedPagedKeys(got), want) {
		t.Errorf("the lineage keys are %v, want the first stored row of each message twice: %v", storedPagedKeys(got), want)
	}
	if reactions := got[1].Message.GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != "+1" || reactions[0].GetAuthor() != "user" {
		t.Errorf("the carried copy reads the reactions %v", reactions)
	}
	// The root alone shows its own messages, the answer included, and an empty lineage reads the session alone
	alone, err := st.Generations(ctx, root, []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{ask.GetId(), answer.GetId(), carried.GetId(), kept.GetId()}; !slices.Equal(storedPagedIDs(alone), want) {
		t.Errorf("the root alone shows %v, want %v", storedPagedIDs(alone), want)
	}
	implied, err := st.Generations(ctx, root, nil)
	if err != nil || !slices.Equal(storedPagedIDs(implied), storedPagedIDs(alone)) {
		t.Errorf("an empty lineage shows %v (%v), want the session alone %v", storedPagedIDs(implied), err, storedPagedIDs(alone))
	}
	if missing, err := st.Generations(ctx, "missing", nil); err != nil || len(missing) != 0 {
		t.Errorf("a session the store does not have shows %v (%v)", storedPagedIDs(missing), err)
	}
}

// A segment pages by slot from either end, each page holding count slots past the cursor's place, the place itself when inclusive. The
// place is where the cursor's message shows now, so a stale position is corrected, and a cursor whose message was taken back keeps its
// position (upstream transcript_segment_page and segment_page_messages)
func TestSegmentPageKeysetsBySlot(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	q1, a1 := plainMessage(sessionsv1.Role_ROLE_USER, "q1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a1")
	q2, a2 := plainMessage(sessionsv1.Role_ROLE_USER, "q2"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a2")
	q3 := plainMessage(sessionsv1.Role_ROLE_USER, "q3")
	storedMessages(t, st, id, q1, a1, q2, a2, q3)
	storedReaction(t, st, id, q3.GetId(), "ok")
	key := func(m *sessionsv1.Message) *sessions.PageKey {
		return &sessions.PageKey{Position: m.GetId(), Durable: m.GetId()}
	}
	page := func(latest bool, after *sessions.PageKey, count int, inclusive bool) sessions.SegmentPage {
		t.Helper()
		got, err := st.SegmentPage(ctx, id, latest, after, count, inclusive)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(name string, got sessions.SegmentPage, texts []string, full bool, edge *sessions.PageKey, start int64) {
		t.Helper()
		if !slices.Equal(storedPagedTexts(got.Messages), texts) || got.Full != full || got.Start != start {
			t.Errorf("%s reads %v, full %v, start %d; want %v, full %v, start %d", name, storedPagedTexts(got.Messages), got.Full, got.Start, texts, full,
				start)
		}
		switch {
		case edge == nil && got.Edge != nil:
			t.Errorf("%s has the edge %v, want none", name, *got.Edge)
		case edge != nil && (got.Edge == nil || *got.Edge != *edge):
			t.Errorf("%s has the edge %v, want %v", name, got.Edge, *edge)
		}
		for _, paged := range got.Messages {
			if paged.Key != *key(paged.Message) {
				t.Errorf("%s keys the row %d as %v", name, paged.Message.GetId(), paged.Key)
			}
		}
	}
	newest := page(true, nil, 2, false)
	check("the newest page", newest, []string{"a2", "q3"}, true, key(a2), a2.GetId())
	if reactions := newest.Messages[1].Message.GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != "ok" {
		t.Errorf("the newest row reads the reactions %v", reactions)
	}
	older := page(true, newest.Edge, 2, false)
	check("the page before it", older, []string{"a1", "q2"}, true, key(a1), a1.GetId())
	check("the oldest page", page(true, older.Edge, 2, false), []string{"q1"}, false, key(q1), q1.GetId())
	first := page(false, nil, 2, false)
	check("the first page from the start", first, []string{"q1", "a1"}, true, key(a1), q1.GetId())
	check("the page after it", page(false, first.Edge, 2, false), []string{"q2", "a2"}, true, key(a2), q2.GetId())
	check("a newest-end page that counts its place", page(true, key(q2), 2, true), []string{"a1", "q2"}, true, key(a1), a1.GetId())
	check("an oldest-end page that counts its place", page(false, key(q2), 2, true), []string{"q2", "a2"}, true, key(a2), q2.GetId())
	check("a page of no slots", page(true, nil, 0, false), nil, true, nil, 0)
	// A cursor names its message by the first stored row: a stale position gives way to where the message shows
	check("a stale position", page(true, &sessions.PageKey{Position: 1, Durable: q3.GetId()}, 2, false), []string{"q2", "a2"}, true, key(q2), q2.GetId())
	storedExec(t, st, `UPDATE messages SET active = 0 WHERE id = ?`, q3.GetId())
	check("a cursor on a message taken back", page(true, &sessions.PageKey{Position: a2.GetId(), Durable: q3.GetId()}, 1, false), []string{"q2"}, true,
		key(q2), q2.GetId())
	if missing, err := st.SegmentPage(ctx, "missing", true, nil, 5, false); err != nil || len(missing.Messages) != 0 || missing.Edge != nil || missing.Full {
		t.Errorf("a session the store does not have reads %v (%v)", storedPagedTexts(missing.Messages), err)
	}
}

// A compaction that folds the head and carries the tail whole leaves the place of every message as it was: a cursor on a carried message
// finds its live copy, the next page skips nothing and shows nothing twice, and the key of a copy holds the first row stored of its message
// (upstream test_a_compaction_between_the_cursor_lookup_and_the_page_read_skips_nothing)
func TestSegmentPageFollowsACompaction(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	list := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "question 1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer 1"),
		plainMessage(sessionsv1.Role_ROLE_USER, "question 2"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer 2"),
		plainMessage(sessionsv1.Role_ROLE_USER, "question 3"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer 3")}
	st, id, _, _ := compressionStore(t, "", list...)
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil || len(stored) != len(list) {
		t.Fatalf("stored %v: %v", stored, err)
	}
	first, err := st.SegmentPage(ctx, id, true, nil, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := storedPagedTexts(first.Messages); !slices.Equal(got, []string{"answer 3"}) {
		t.Fatalf("the newest page reads %v", got)
	}
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + "\none", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, stored[2].GetId(), compressionRevision(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	rest, err := st.SegmentPage(ctx, id, true, first.Edge, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := storedPagedTexts(rest.Messages), []string{"question 1", "answer 1", "question 2", "answer 2", "question 3"}; !slices.Equal(got, want) {
		t.Fatalf("the page before the cursor reads %v, want %v", got, want)
	}
	if rest.Full {
		t.Error("a page that read every slot left is full")
	}
	for i, paged := range rest.Messages {
		if want := (sessions.PageKey{Position: stored[i].GetId(), Durable: stored[i].GetId()}); paged.Key != want {
			t.Errorf("%q is keyed %v, want %v", paged.Message.GetText(), paged.Key, want)
		}
	}
	if carried := rest.Messages[3].Message; carried.GetId() == stored[3].GetId() || carried.GetCompacted() {
		t.Errorf("the carried answer shows the row %d (folded %v), want its live copy", carried.GetId(), carried.GetCompacted())
	}
}

// storedHandoffJoin is the one join the handoff lookup stands for: each shown row and every earlier row of the lineage with its uid that
// can hold a handoff, by shown row and then id
func storedHandoffJoin(t *testing.T, st *store, shown []int64, segments []string) map[int64][]int64 {
	t.Helper()
	asked, err := storedIDs(shown)
	if err != nil {
		t.Fatal(err)
	}
	lineage, err := storedIDs(segments)
	if err != nil {
		t.Fatal(err)
	}
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	rows, err := db.QueryContext(t.Context(), `SELECT w.id, g.id FROM messages w JOIN messages g ON g.session_id IN (SELECT value FROM json_each(?1))
		AND (g.id = w.id OR (w.message_uid <> '' AND g.message_uid = w.message_uid AND g.id < w.id))
		WHERE w.id IN (SELECT value FROM json_each(?2)) AND g.role IN ('user', 'assistant')
		AND (g.summary = 1 OR instr(g.content, ?3) > 0 OR instr(g.api_content, ?3) > 0) ORDER BY w.id, g.id`, lineage, asked, sessions.SummaryPrefix)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var held, row int64
		if err := rows.Scan(&held, &row); err != nil {
			t.Fatal(err)
		}
		out[held] = append(out[held], row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func storedHeldIDs(found map[int64][]*sessionsv1.Message) map[int64][]int64 {
	out := map[int64][]int64{}
	for shown, list := range found {
		for _, m := range list {
			out[shown] = append(out[shown], m.GetId())
		}
	}
	return out
}

// The handoff lookup finds what the one join over the shown rows finds, over copies of a carrier in every state: live in an earlier
// segment, folded and taken back in the tip, and a later copy, which an earlier shown row never holds (upstream
// test_the_handoff_lookup_finds_what_one_join_over_the_shown_rows_found)
func TestHandoffRowsFindWhatOneJoinFinds(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root, tip := storedSession(t, st, nil), storedSession(t, st, nil)
	type row struct {
		session, text, uid string
		role               sessionsv1.Role
		compacted, removed bool
	}
	rows := []row{
		{session: root, role: sessionsv1.Role_ROLE_USER, text: "question"},
		{session: root, role: sessionsv1.Role_ROLE_USER, text: contexts.Handoff + " one", uid: "U"},
		{session: tip, role: sessionsv1.Role_ROLE_USER, text: contexts.Handoff + " one, wrapped again", uid: "U"},
		{session: tip, role: sessionsv1.Role_ROLE_USER, text: "one, unwrapped", uid: "U"},
		{session: tip, role: sessionsv1.Role_ROLE_USER, text: contexts.Handoff + " two", uid: "V", compacted: true},
		{session: tip, role: sessionsv1.Role_ROLE_USER, text: contexts.Handoff + " two, taken back", uid: "V", removed: true},
		{session: tip, role: sessionsv1.Role_ROLE_USER, text: "two, carried", uid: "V"},
		{session: tip, role: sessionsv1.Role_ROLE_ASSISTANT, text: "answer"},
	}
	ids := make([]int64, len(rows))
	for i, r := range rows {
		m := &sessionsv1.Message{Role: r.role, Text: r.text, Uid: r.uid, Compacted: r.compacted, Removed: r.removed}
		storedMessages(t, st, r.session, m)
		ids[i] = m.GetId()
	}
	lookup := func(shown []int64, segments []string) map[int64][]*sessionsv1.Message {
		t.Helper()
		found, err := st.HandoffRows(ctx, shown, segments)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	for _, shown := range [][]int64{ids, ids[1:4], {ids[1]}, ids[3:], {ids[6]}} {
		got, want := storedHeldIDs(lookup(shown, []string{root, tip})), storedHandoffJoin(t, st, shown, []string{root, tip})
		if !maps.EqualFunc(got, want, slices.Equal[[]int64]) {
			t.Errorf("for the shown rows %v the lookup finds %v, the join %v", shown, got, want)
		}
	}
	all := lookup(ids, []string{root, tip})
	want := map[int64][]int64{ids[1]: {ids[1]}, ids[2]: {ids[1], ids[2]}, ids[3]: {ids[1], ids[2]}, ids[4]: {ids[4]}, ids[5]: {ids[4], ids[5]},
		ids[6]: {ids[4], ids[5]}}
	if got := storedHeldIDs(all); !maps.EqualFunc(got, want, slices.Equal[[]int64]) {
		t.Errorf("the lookup over every row finds %v, want %v", got, want)
	}
	// A row that several shown messages hold reaches each of them as a message of its own
	if a, b := all[ids[2]][0], all[ids[3]][0]; a == b || !proto.Equal(a, b) {
		t.Errorf("the row held twice comes as one shared message (%v) or as two that differ", a == b)
	}
	if got := storedHeldIDs(lookup([]int64{ids[1]}, []string{root, tip})); !maps.EqualFunc(got, map[int64][]int64{ids[1]: {ids[1]}},
		slices.Equal[[]int64]) {
		t.Errorf("a shown row holds a later copy: %v", got)
	}
	// Copies come from the lineage given, and the shown row holds itself only when it is in that lineage
	if got := storedHeldIDs(lookup([]int64{ids[3]}, []string{tip})); !maps.EqualFunc(got, map[int64][]int64{ids[3]: {ids[2]}}, slices.Equal[[]int64]) {
		t.Errorf("over the tip alone the unwrapped row holds %v", got)
	}
	if got := lookup([]int64{ids[1]}, []string{tip}); len(got) != 0 {
		t.Errorf("a carrier outside the lineage holds %v", storedHeldIDs(got))
	}
	if got := lookup(nil, []string{root}); got == nil || len(got) != 0 {
		t.Errorf("no shown rows find %v", got)
	}
}

// Over a long segment the lookup finds the one carrier among every shown row, and the shown row holds its own whole body (upstream
// test_the_handoff_lookup_for_every_row_of_a_long_segment_stays_linear and test_an_ordinary_shown_row_is_read_for_its_id_uid_and_flag_only)
func TestHandoffRowsOverALongSegment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	var list []*sessionsv1.Message
	for range 300 {
		list = append(list, plainMessage(sessionsv1.Role_ROLE_USER, "question"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer"))
	}
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "wrapped", Sent: contexts.PriorHeader + "\nwrapped\n\n" +
		contexts.Delimiter + "\n\n" + contexts.Handoff + " what came before", Summary: true}
	list = append(list, carrier)
	storedMessages(t, st, id, list...)
	ids := make([]int64, len(list))
	for i, m := range list {
		ids[i] = m.GetId()
	}
	found, err := st.HandoffRows(ctx, ids, []string{id})
	if err != nil {
		t.Fatal(err)
	}
	if got := storedHeldIDs(found); !maps.EqualFunc(got, map[int64][]int64{carrier.GetId(): {carrier.GetId()}}, slices.Equal[[]int64]) {
		t.Fatalf("the long segment holds %v", got)
	}
	if body := found[carrier.GetId()][0]; body.GetSent() != carrier.GetSent() || !body.GetSummary() || body.GetText() != "wrapped" {
		t.Errorf("the carrier reads as %v", body)
	}
}

// The handoff lookup runs the same few statements whatever the number of shown rows asked about: the shown rows by id without their bodies,
// the earlier copies of their messages on the session and uid index, the whole rows of only the shown rows that can hold a handoff
// themselves, and the reactions of what it found. A large ordinary row is never read whole a second time (upstream
// test_the_handoff_lookup_for_every_row_of_a_long_segment_stays_linear and test_an_ordinary_shown_row_is_read_for_its_id_uid_and_flag_only)
func TestHandoffRowsReadBodiesOfHoldersAlone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	var list []*sessionsv1.Message
	for range 300 {
		list = append(list, plainMessage(sessionsv1.Role_ROLE_USER, strings.Repeat("x", 4096)), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer"))
	}
	carrier := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + " what came before", Summary: true}
	list = append(list, carrier)
	storedMessages(t, st, id, list...)
	ids := make([]int64, len(list))
	for i, m := range list {
		ids[i] = m.GetId()
	}
	lineage, err := storedIDs([]string{id})
	if err != nil {
		t.Fatal(err)
	}
	db := readDB(t, st)
	for _, shown := range [][]int64{ids[len(ids)-1:], ids[len(ids)-3:], ids} {
		asked, err := storedIDs(shown)
		if err != nil {
			t.Fatal(err)
		}
		log := &lineageReadLog{q: db}
		found, err := handoffRows(ctx, log, asked, lineage)
		if err != nil {
			t.Fatal(err)
		}
		if got := storedHeldIDs(found); !maps.EqualFunc(got, map[int64][]int64{carrier.GetId(): {carrier.GetId()}}, slices.Equal[[]int64]) {
			t.Errorf("asking about %d rows finds %v", len(shown), got)
		}
		if len(log.reads) != 4 {
			t.Errorf("asking about %d rows runs %d statements, want 4", len(shown), len(log.reads))
		}
		whole := 0
		for _, read := range log.reads {
			if !strings.Contains(read.text, messageColumns) {
				continue
			}
			if strings.Contains(read.text, "FROM messages WHERE id IN") {
				whole++
				if len(read.args) != 1 || read.args[0] != fmt.Sprintf("[%d]", carrier.GetId()) {
					t.Errorf("asking about %d rows reads the whole rows %v, want the carrier alone", len(shown), read.args)
				}
			} else if !strings.Contains(read.text, "INDEXED BY idx_messages_session_uid") {
				t.Errorf("asking about %d rows reads whole rows with %s", len(shown), read.text)
			}
		}
		if whole != 1 {
			t.Errorf("asking about %d rows reads whole shown rows %d times, want once", len(shown), whole)
		}
	}
}

// A bare tool marker that the template of a local model left as the text of an assistant message with tool calls reads as no text on every
// transcript read, as a resume reads it, and the calls and the stored text stay (upstream _strip_stale_tool_call_markers in
// display_generations and segment_page_messages, and test_sql_paged_rows_get_the_resumes_normalization_across_a_page_edge)
func TestStoredReadsBlankABareToolMarker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	marked, worded := callMessage("m1", "{}"), callMessage("m2", "{}")
	marked.Text, worded.Text = "[memory]", "Saving that now."
	storedMessages(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "remember this"), marked, resultMessage("m1", "saved"), worded,
		resultMessage("m2", "saved again"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "[memory]"))
	want := []string{"remember this", "", "saved", "Saving that now.", "saved again", "[memory]"}
	generations, err := st.Generations(ctx, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, err := st.SegmentPage(ctx, id, false, nil, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	for name, read := range map[string][]sessions.Paged{"the lineage": generations, "the segment page": page.Messages} {
		if got := storedPagedTexts(read); !slices.Equal(got, want) {
			t.Errorf("%s reads %q, want %q", name, got, want)
			continue
		}
		if calls := read[1].Message.GetToolCalls(); len(calls) != 1 || calls[0].GetId() != "m1" {
			t.Errorf("%s reads the calls %v of the marked message", name, calls)
		}
	}
	var stored string
	if err := readDB(t, st).QueryRowContext(ctx, `SELECT content FROM messages WHERE id = ?`, marked.GetId()).Scan(&stored); err != nil || stored != "[memory]" {
		t.Errorf("the stored row holds %q (%v), want its text kept", stored, err)
	}
}

// A handoff the client holds is found among the stored copies that a shown message at a slot below the bound holds: by uid, or without
// one by its stored text among the copies without a uid alone, in id order (upstream transcript_handoffs_shown_before and
// test_a_handoff_shown_before_a_slot_is_found_by_its_uid)
func TestHandoffsBeforeFindHeldCopies(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := storedSession(t, st, nil)
	ask := plainMessage(sessionsv1.Role_ROLE_USER, "ask")
	folded := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + " so far", Uid: "C", Summary: true, Compacted: true}
	live := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + " so far, again", Uid: "C", Summary: true}
	answer := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer")
	// A handoff no user is shown: its one row is model-only
	unseen := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + " unseen", Uid: "D", Summary: true, ModelOnly: true}
	storedMessages(t, st, id, ask, folded, live, answer, unseen)
	storedReaction(t, st, id, live.GetId(), "seen")
	before := func(bound int64, handoffs ...sessions.Handoff) []*sessionsv1.Message {
		t.Helper()
		found, err := st.HandoffsBefore(ctx, id, bound, handoffs)
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	byUID := before(folded.GetId()+1, sessions.Handoff{UID: "C"})
	if got, want := rowIDList(byUID), []int64{folded.GetId(), live.GetId()}; !slices.Equal(got, want) {
		t.Errorf("by uid below the slot after the carrier: %v, want %v", got, want)
	}
	if reactions := byUID[1].GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != "seen" {
		t.Errorf("the live carrier reads the reactions %v", reactions)
	}
	if got := rowIDList(before(folded.GetId(), sessions.Handoff{UID: "C"})); len(got) != 0 {
		t.Errorf("by uid below the carrier's own slot: %v, want none", got)
	}
	// A handoff without a uid never matches a copy that has one, whatever its text
	if got := rowIDList(before(answer.GetId(), sessions.Handoff{Text: folded.GetText()})); len(got) != 0 {
		t.Errorf("by the stored text of a copy with a uid: %v, want none", got)
	}
	if got := rowIDList(before(answer.GetId(), sessions.Handoff{Text: "nothing stored says this"})); len(got) != 0 {
		t.Errorf("by a text nothing stores: %v", got)
	}
	// A stored copy without a uid is matched by its text, and only below its own slot
	bare := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: contexts.Handoff + " kept without a uid", Summary: true}
	storedMessages(t, st, id, bare)
	storedExec(t, st, `UPDATE messages SET message_uid = '' WHERE id = ?`, bare.GetId())
	if got, want := rowIDList(before(bare.GetId()+1, sessions.Handoff{Text: bare.GetText()})), []int64{bare.GetId()}; !slices.Equal(got, want) {
		t.Errorf("by the stored text of a copy without a uid: %v, want %v", got, want)
	}
	if got := rowIDList(before(bare.GetId(), sessions.Handoff{Text: bare.GetText()})); len(got) != 0 {
		t.Errorf("by the stored text below the copy's own slot: %v, want none", got)
	}
	if got := rowIDList(before(unseen.GetId()+1, sessions.Handoff{UID: "D"})); len(got) != 0 {
		t.Errorf("a handoff that no shown message holds: %v", got)
	}
	if got := before(answer.GetId()); len(got) != 0 {
		t.Errorf("no handoffs find %v", rowIDList(got))
	}
}

// The calls before a row are the calls with their uids of the newest assistant rows that call tools, over every segment and every
// visibility, nearest first and at most the limit, CallsLimit when none is named (upstream transcript_tool_calls_before)
func TestCallsBeforeReadNearestFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root, tip := storedSession(t, st, nil), storedSession(t, st, nil)
	c1 := callMessage("c1", `{"command": "ls"}`)
	storedMessages(t, st, root, c1)
	c2, c3, c4 := callMessage("c2", "{}"), callMessage("c3", "{}"), callMessage("c4", "{}")
	c3.Removed = true
	storedMessages(t, st, tip, c2, c3, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "no calls"), c4)
	for _, m := range []*sessionsv1.Message{c1, c2, c3, c4} {
		if m.GetToolCalls()[0].GetUid() == "" {
			t.Fatalf("the stored call %s has no uid", m.GetToolCalls()[0].GetId())
		}
	}
	calls := func(segments []string, before int64, limit int) []string {
		t.Helper()
		got, err := st.CallsBefore(ctx, segments, before, limit)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, list := range got {
			for _, call := range list {
				out = append(out, call.GetId()+":"+call.GetUid())
			}
		}
		return out
	}
	named := func(list ...*sessionsv1.Message) []string {
		var out []string
		for _, m := range list {
			out = append(out, m.GetToolCalls()[0].GetId()+":"+m.GetToolCalls()[0].GetUid())
		}
		return out
	}
	if got, want := calls([]string{root, tip}, c4.GetId(), 2), named(c3, c2); !slices.Equal(got, want) {
		t.Errorf("two rows before c4: %v, want %v", got, want)
	}
	if got, want := calls([]string{root, tip}, c4.GetId(), 0), named(c3, c2, c1); !slices.Equal(got, want) {
		t.Errorf("no limit named: %v, want %v", got, want)
	}
	if got, want := calls([]string{tip}, c4.GetId()+1, 10), named(c4, c3, c2); !slices.Equal(got, want) {
		t.Errorf("the tip alone: %v, want %v", got, want)
	}
	if got := calls(nil, c4.GetId(), 0); len(got) != 0 {
		t.Errorf("no segments read %v", got)
	}
}

// A cursor's counts tell an append from every other change: the session's own active rows count up to the cursor, the other segments'
// active rows count whole, every row that is not active counts, and the revisions add up (upstream transcript_cursor_state)
func TestCursorStateCountsTheLineage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root, tip := storedSession(t, st, nil), storedSession(t, st, nil)
	storedMessages(t, st, root, plainMessage(sessionsv1.Role_ROLE_USER, "r1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "r2"),
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "r3", Removed: true})
	t1, t2 := plainMessage(sessionsv1.Role_ROLE_USER, "t1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "t2")
	storedMessages(t, st, tip, t1, t2, plainMessage(sessionsv1.Role_ROLE_USER, "t3"),
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "t4", Compacted: true})
	storedExec(t, st, `UPDATE messages SET content = 'r1, edited' WHERE session_id = ? AND content = 'r1'`, root)
	state := func(through int64, lineage []string) sessions.CursorState {
		t.Helper()
		got, err := st.CursorState(ctx, tip, through, lineage)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	revisions := revisionOf(t, st, root) + revisionOf(t, st, tip)
	if revisions == 0 {
		t.Fatal("an edit in place moved no revision")
	}
	at := state(t2.GetId(), []string{root, tip})
	if want := (sessions.CursorState{Live: 4, Inactive: 2, Revision: revisions}); at != want {
		t.Errorf("the lineage counts %+v, want %+v", at, want)
	}
	if got, want := state(t2.GetId(), nil), (sessions.CursorState{Live: 2, Inactive: 1, Revision: revisionOf(t, st, tip)}); got != want {
		t.Errorf("an empty lineage counts %+v, want the session alone %+v", got, want)
	}
	// An append to the session moves none of the counts
	storedMessages(t, st, tip, plainMessage(sessionsv1.Role_ROLE_USER, "t5"))
	if got := state(t2.GetId(), []string{root, tip}); got != at {
		t.Errorf("after an append the lineage counts %+v, want %+v", got, at)
	}
	// A reaction a transcript shows moves the revision alone, and so does taking it back (upstream
	// test_the_cursor_state_tells_an_append_from_every_other_change)
	previous := at
	for _, emoji := range []string{"+1", "+1"} {
		if _, found, err := st.React(ctx, tip, t1.GetId(), emoji, "user"); err != nil || !found {
			t.Fatalf("the reaction on the row %d was not stored (%v)", t1.GetId(), err)
		}
		got := state(t2.GetId(), []string{root, tip})
		if got.Live != previous.Live || got.Inactive != previous.Inactive || got.Revision == previous.Revision {
			t.Errorf("after a reaction write the lineage counts %+v, want %+v with another revision", got, previous)
		}
		previous = got
	}
	if got, err := st.CursorState(ctx, "missing", 10, nil); err != nil || got != (sessions.CursorState{}) {
		t.Errorf("a session the store does not have counts %+v (%v)", got, err)
	}
}

// The transcript of a subagent session reads its resume lineage, and every other session reads itself alone, so a session reserved for a
// subagent never reads its parent's earlier segments as its own (upstream transcript_lineage_ids)
func TestTranscriptLineageOfASubagent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	parent := ownedTestSession(t, st)
	if err := st.Append(ctx, parent, plainMessage(sessionsv1.Role_ROLE_USER, "go")); err != nil {
		t.Fatal(err)
	}
	sub := storedSession(t, st, &sessionsv1.Session{Source: sessions.SourceSubagent, Relation: sessions.RelationSubagent, ParentId: parent,
		SubagentId: "agent-1"})
	if err := st.Own(ctx, sub); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, sub, plainMessage(sessionsv1.Role_ROLE_USER, "task")); err != nil {
		t.Fatal(err)
	}
	if got, err := st.TranscriptLineage(ctx, sub); err != nil || !slices.Equal(got, []string{sub}) {
		t.Errorf("a subagent session nothing continued reads %v (%v), want itself", got, err)
	}
	child, err := st.Continue(ctx, sub, compressionRevision(t, st, sub), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.TranscriptLineage(ctx, child.GetId()); err != nil || !slices.Equal(got, []string{sub, child.GetId()}) {
		t.Errorf("the continued subagent reads %v (%v), want %v", got, err, []string{sub, child.GetId()})
	}
	resume, err := st.ResumeLineage(ctx, child.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.TranscriptLineage(ctx, child.GetId()); err != nil || !slices.Equal(got, resume) {
		t.Errorf("a subagent session reads %v (%v), its resume lineage is %v", got, err, resume)
	}
	parentChild, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("parent so far")})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.TranscriptLineage(ctx, parentChild.GetId()); err != nil || !slices.Equal(got, []string{parentChild.GetId()}) {
		t.Errorf("a continuation that is no subagent session reads %v (%v), want itself alone", got, err)
	}
	if got, err := st.TranscriptLineage(ctx, "missing"); err != nil || !slices.Equal(got, []string{"missing"}) {
		t.Errorf("a session the store does not have reads %v (%v), want itself alone", got, err)
	}
}
