package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// rowsTexts returns the text of each message in order
func rowsTexts(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetText()
	}
	return out
}

// rowsAll reads every row of the session, of every visibility, in id order
func rowsAll(t *testing.T, st *store, id string) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Messages(t.Context(), id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// rowsCounts reads the message and tool call counts of the session
func rowsCounts(t *testing.T, st *store, id string) (int64, int64) {
	t.Helper()
	var messages, calls int64
	if err := st.readRetrying(t.Context(), func(db *sql.DB) error {
		return db.QueryRowContext(t.Context(), `SELECT message_count, tool_call_count FROM sessions WHERE id = ?`, id).Scan(&messages, &calls)
	}); err != nil {
		t.Fatal(err)
	}
	return messages, calls
}

// rowsExec runs one statement in a write of the store
func rowsExec(t *testing.T, st *store, text string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), text, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Each replace mode makes the messages the live transcript and sets the counts to the rows left live: ReplaceAll leaves no trace of the old
// rows, ReplaceArchive keeps the old rows rewound and the leading rows the replacement repeats in place, and ReplaceLive spares every row
// that is not active
func TestReplaceTakesEachMode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	seed := func() string {
		id := ownedTestSession(t, st)
		reply := callMessage("old", "{}")
		reply.Text = "old-assistant"
		if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "old-user"), reply); err != nil {
			t.Fatal(err)
		}
		return id
	}

	all := seed()
	if err := st.Replace(ctx, all, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "new-user")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(rowsAll(t, st, all)); !slices.Equal(got, []string{"new-user"}) {
		t.Errorf("after ReplaceAll the session stores %v", got)
	}
	if messages, calls := rowsCounts(t, st, all); messages != 1 || calls != 0 {
		t.Errorf("after ReplaceAll the session counts %d messages and %d calls, want 1 and 0", messages, calls)
	}

	archive := seed()
	reply := callMessage("new", "{}")
	reply.Text = "new-assistant"
	reply.ToolCalls = append(reply.ToolCalls, &sessionsv1.ToolCall{Id: "new-2", Name: "terminal", Arguments: "{}"})
	replacement := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "new-user"), reply}
	if err := st.Replace(ctx, archive, sessions.ReplaceArchive, false, replacement); err != nil {
		t.Fatal(err)
	}
	model, err := st.Messages(ctx, archive, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(model); !slices.Equal(got, []string{"new-user", "new-assistant"}) || !slices.Equal(rowIDList(model), rowIDList(replacement)) {
		t.Errorf("after ReplaceArchive the model reads %v as %v, want the replacement stored as %v", got, rowIDList(model), rowIDList(replacement))
	}
	everything := rowsAll(t, st, archive)
	if got := rowsTexts(everything); !slices.Equal(got, []string{"old-user", "old-assistant", "new-user", "new-assistant"}) ||
		!everything[0].GetRemoved() || !everything[1].GetRemoved() {
		t.Errorf("after ReplaceArchive the session stores %v, the old rows rewound %v and %v", got, everything[0].GetRemoved(), everything[1].GetRemoved())
	}
	if messages, calls := rowsCounts(t, st, archive); messages != 2 || calls != 2 {
		t.Errorf("after ReplaceArchive the session counts %d messages and %d calls, want 2 and 2", messages, calls)
	}

	live := seed()
	if err := st.Replace(ctx, live, sessions.ReplaceArchive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "gen-2")}); err != nil {
		t.Fatal(err)
	}
	if err := st.Replace(ctx, live, sessions.ReplaceLive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "gen-3")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(rowsAll(t, st, live)); !slices.Equal(got, []string{"old-user", "old-assistant", "gen-3"}) {
		t.Errorf("after ReplaceLive the session stores %v", got)
	}
	if err := st.Replace(ctx, live, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "gen-4")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(rowsAll(t, st, live)); !slices.Equal(got, []string{"gen-4"}) {
		t.Errorf("after ReplaceAll the session stores %v", got)
	}

	// An empty replacement leaves no active row
	if err := st.Replace(ctx, live, sessions.ReplaceArchive, false, nil); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, live); err != nil || len(ids) != 0 {
		t.Errorf("an empty replacement leaves the active rows %v (%v)", ids, err)
	}
}

// ReplaceArchive keeps in place the leading active rows the replacement repeats, with their ids, and gives the repeated messages what an
// insert would have given them. The rows a compaction folded stay folded, the divergent live rows are rewound, and the notices after them
// move to the last row kept
func TestReplaceArchiveKeepsTheRepeatedRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	oldUser, oldReply := plainMessage(sessionsv1.Role_ROLE_USER, "old-u"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "old-a")
	if err := st.Append(ctx, id, oldUser, oldReply); err != nil {
		t.Fatal(err)
	}
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "SUMMARY", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, oldReply.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	liveUser, liveReply := plainMessage(sessionsv1.Role_ROLE_USER, "live-u"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "live-a")
	if err := st.Append(ctx, id, liveUser, liveReply); err != nil {
		t.Fatal(err)
	}
	if err := st.Note(ctx, id, liveReply.GetId(), "a notice after the live reply"); err != nil {
		t.Fatal(err)
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	again, edited := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "  SUMMARY \n"}, plainMessage(sessionsv1.Role_ROLE_USER, "edited-u")
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, []*sessionsv1.Message{again, edited}); err != nil {
		t.Fatal(err)
	}
	stored := model[0]
	if again.GetId() != stored.GetId() || again.GetUid() != stored.GetUid() || again.GetVersion() != stored.GetVersion() || !again.GetTime().AsTime().Equal(stored.GetTime().AsTime()) {
		t.Errorf("the repeated summary took id %d, uid %q and version %q, want the stored row's %d, %q and %q", again.GetId(), again.GetUid(),
			again.GetVersion(), stored.GetId(), stored.GetUid(), stored.GetVersion())
	}
	after, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(after); !slices.Equal(got, []int64{stored.GetId(), edited.GetId()}) {
		t.Errorf("the model reads the rows %v, want the kept summary %d and the new row %d", got, stored.GetId(), edited.GetId())
	}
	for _, m := range rowsAll(t, st, id) {
		switch m.GetId() {
		case oldUser.GetId(), oldReply.GetId():
			if !m.GetCompacted() {
				t.Errorf("the folded row %q lost its fold", m.GetText())
			}
		case liveUser.GetId(), liveReply.GetId():
			if !m.GetRemoved() {
				t.Errorf("the divergent row %q is not rewound", m.GetText())
			}
		}
	}
	if got := rowsTexts(shownMessages(t, st, id)); !slices.Equal(got, []string{"old-u", "old-a", "edited-u"}) {
		t.Errorf("the user is shown %v", got)
	}
	if messages, _ := rowsCounts(t, st, id); messages != 2 {
		t.Errorf("the session counts %d messages, want 2", messages)
	}
	notes, err := st.Notes(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].After != liveUser.GetId()-1 {
		t.Errorf("the notice is placed after %v, want after the row before %d", notes, liveUser.GetId())
	}
}

// Replace refuses before it writes: a live turn lease or summary lock with guard, a session a summary ended with the tip to go on in, a
// session this process does not run, a session the store does not have, and a missing message or an unknown mode
func TestReplaceRefusesBeforeItWrites(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "kept-u"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "kept-a")); err != nil {
		t.Fatal(err)
	}
	before := rowIDList(rowsAll(t, st, id))
	unchanged := func(what string) {
		t.Helper()
		if got := rowIDList(rowsAll(t, st, id)); !slices.Equal(got, before) {
			t.Errorf("%s left the rows %v, want %v", what, got, before)
		}
	}
	edit := func() []*sessionsv1.Message {
		return []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "edited")}
	}

	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("the turn lease was not taken: %v", err)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, edit()); !errors.Is(err, fault.ErrTurnLeaseLost) ||
		!strings.Contains(err.Error(), "A turn is running") {
		t.Fatalf("a guarded replace under a live turn lease answered %v", err)
	}
	unchanged("a refused replace")
	if expiry, err := st.Coordination().TurnLeaseExpiry(ctx, id, "live-turn"); err != nil || expiry.IsZero() {
		t.Errorf("the refusal took the lease from its holder: %v, %v", expiry, err)
	}
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	if won, err := st.Coordination().TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("the summary lock was not taken: %v", err)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, edit()); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("a guarded replace under a live summary lock answered %v", err)
	}
	unchanged("a replace refused for the summary lock")
	// Without the guard no lease or lock is read
	unguarded := edit()
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, unguarded); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(unguarded)) {
		t.Errorf("the unguarded replace left the active rows %v (%v)", ids, err)
	}
	before = rowIDList(rowsAll(t, st, id))

	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "x"), nil}); err == nil {
		t.Error("a replacement with a missing message was stored")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("a replacement with a missing message answered %v", err)
	}
	if refusal, ok := fault.Refused(st.Replace(ctx, id, sessions.ReplaceMode(9), false, edit())); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Error("an unknown replace mode was not refused as invalid_params")
	}
	unchanged("an invalid replacement")
	if err := st.Coordination().ReleaseCompressionLock(ctx, id, "compressor"); err != nil {
		t.Fatal(err)
	}

	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	for _, guard := range []bool{false, true} {
		var closed *fault.CompressionClosed
		if err := st.Replace(ctx, id, sessions.ReplaceArchive, guard, edit()); !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
			t.Errorf("a replace of a session a summary ended answered %v", err)
		}
	}
	unchanged("a replace of an ended session")

	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Replace(ctx, created.GetId(), sessions.ReplaceAll, false, edit()); !errors.Is(err, sessions.ErrNotOwned) {
		t.Errorf("a replace of a session this process does not run answered %v", err)
	}
	if err := st.Replace(ctx, "missing", sessions.ReplaceAll, false, edit()); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a replace of a missing session answered %v", err)
	}
}

// ReplaceLive deletes the live row of a pruned message and spares its archived twin, which takes the place of the message's first row, so
// a later insert of the message lands at the same place and the message shows once
func TestReplaceLiveReslotsAPrunedMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, call, result := plainMessage(sessionsv1.Role_ROLE_USER, "run it"), callMessage("call-1", "{}"), resultMessage("call-1", "long output")
	if err := st.Append(ctx, id, ask, call, result); err != nil {
		t.Fatal(err)
	}
	twin := pruneRow(t, st, result.GetId(), "[pruned]")
	if err := st.Replace(ctx, id, sessions.ReplaceLive, false, nil); err != nil {
		t.Fatal(err)
	}
	if slot := displaySlot(t, st, twin); slot.Valid {
		t.Errorf("the twin keeps the slot %d of a deleted row", slot.Int64)
	}
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, []int64{twin}) {
		t.Errorf("the user is shown %v, want the archived body %d", got, twin)
	}
	again := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "[pruned]", ToolCallId: "call-1", ToolName: "terminal", Uid: result.GetUid(),
		ModelOnly: true}
	if err := st.Replace(ctx, id, sessions.ReplaceLive, false, []*sessionsv1.Message{again}); err != nil {
		t.Fatal(err)
	}
	if slot := displaySlot(t, st, again.GetId()); !slot.Valid || slot.Int64 != twin {
		t.Errorf("the message stored again has the slot %v, want the twin %d", slot, twin)
	}
	shown := shownMessages(t, st, id)
	if got := rowIDList(shown); !slices.Equal(got, []int64{twin}) || shown[0].GetText() != "long output" {
		t.Errorf("the user is shown %v, want the archived body %d once", got, twin)
	}
}

// Empty deletes every row of every visibility with the reactions on them, sets the counts to zero and takes no guard, so a session a summary
// ended is emptied too. Its notices stay, placed before the rows that are gone, and a session the store does not have stays absent
func TestEmptyDeletesEveryRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, call, reply := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), callMessage("call-1", "{}"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, ask, call, reply); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Rewind(ctx, id, ask.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "again"), callMessage("call-2", "{}")); err != nil {
		t.Fatal(err)
	}
	rowsExec(t, st, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at) VALUES (?, ?, 'user', 'x', 1)`, reply.GetId(), id)
	if err := st.Note(ctx, id, reply.GetId(), "a notice"); err != nil {
		t.Fatal(err)
	}
	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	if err := st.Empty(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got := rowsAll(t, st, id); len(got) != 0 {
		t.Errorf("the emptied session keeps %v", rowsTexts(got))
	}
	if messages, calls := rowsCounts(t, st, id); messages != 0 || calls != 0 {
		t.Errorf("the emptied session counts %d messages and %d calls", messages, calls)
	}
	var reactions int
	var reason string
	if err := st.readRetrying(ctx, func(db *sql.DB) error {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM message_reactions WHERE session_id = ?`, id).Scan(&reactions); err != nil {
			return err
		}
		return db.QueryRowContext(ctx, `SELECT end_reason FROM sessions WHERE id = ?`, id).Scan(&reason)
	}); err != nil {
		t.Fatal(err)
	}
	if reactions != 0 || reason != sessions.EndCompression {
		t.Errorf("the emptied session keeps %d reactions and ends for %q", reactions, reason)
	}
	notes, err := st.Notes(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].After != ask.GetId()-1 {
		t.Errorf("the notice is placed after %v, want after %d", notes, ask.GetId()-1)
	}
	if err := st.Empty(ctx, "missing"); err != nil {
		t.Errorf("emptying a missing session answered %v", err)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("emptying a missing session made it: %v", err)
	}
}

// The reads answer from the active rows of the named session alone: ids and the newest id, the active row that still carries a message, the
// newest row of a role with an offset and blank rows skipped, the newest role that is not a system row and the role of one row. The platform
// probe reads every row of the session through its partial index and matches one line of a many-line id, and the pull request scan reads
// the tool rows of every session given, oldest first
func TestRowReadsAnswerFromTheActiveRows(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id, other := ownedTestSession(t, st), ownedTestSession(t, st)
	first, reply := plainMessage(sessionsv1.Role_ROLE_USER, "first"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	second, answer := plainMessage(sessionsv1.Role_ROLE_USER, "second"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer")
	blank, system := plainMessage(sessionsv1.Role_ROLE_USER, "    "), plainMessage(sessionsv1.Role_ROLE_SYSTEM, "a system note")
	first.PlatformId, second.PlatformId = "p-1", "p-2\np-3"
	if err := st.Append(ctx, id, first, reply, second, answer, blank, system); err != nil {
		t.Fatal(err)
	}
	pull := resultMessage("call-x", "opened https://example.com/x/pull/7")
	if err := st.Append(ctx, other, plainMessage(sessionsv1.Role_ROLE_USER, "open it"), callMessage("call-x", "{}"), pull); err != nil {
		t.Fatal(err)
	}
	later := resultMessage("call-y", "see https://example.com/y/pull/8")
	if err := st.Append(ctx, id, later); err != nil {
		t.Fatal(err)
	}
	all := []*sessionsv1.Message{first, reply, second, answer, blank, system, later}

	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(all)) {
		t.Errorf("the active ids are %v (%v), want %v", ids, err, rowIDList(all))
	}
	if ids, err := st.ActiveIDs(ctx, "nobody"); err != nil || len(ids) != 0 {
		t.Errorf("a missing session has the active ids %v (%v)", ids, err)
	}
	if last, err := st.Watermark(ctx, id); err != nil || last != later.GetId() {
		t.Errorf("the watermark is %d (%v), want %d", last, err, later.GetId())
	}
	if last, err := st.Watermark(ctx, "nobody"); err != nil || last != 0 {
		t.Errorf("a missing session has the watermark %d (%v)", last, err)
	}
	for _, c := range []struct {
		role   sessionsv1.Role
		offset int
		text   bool
		want   int64
	}{
		{sessionsv1.Role_ROLE_USER, 0, true, second.GetId()},
		{sessionsv1.Role_ROLE_USER, 0, false, blank.GetId()},
		{sessionsv1.Role_ROLE_USER, 1, true, first.GetId()},
		{sessionsv1.Role_ROLE_USER, 2, true, 0},
		{sessionsv1.Role_ROLE_ASSISTANT, 0, true, answer.GetId()},
		{sessionsv1.Role_ROLE_TOOL, 0, true, 0},
		{sessionsv1.Role_ROLE_USER, -1, true, 0},
	} {
		if got, err := st.LatestRow(ctx, id, c.role, c.offset, c.text); err != nil || got != c.want {
			t.Errorf("the latest %v row offset %d text %v is %d (%v), want %d", c.role, c.offset, c.text, got, err, c.want)
		}
	}
	if got, err := st.LatestRow(ctx, "nobody", sessionsv1.Role_ROLE_USER, 0, true); err != nil || got != 0 {
		t.Errorf("a missing session has the latest row %d (%v)", got, err)
	}
	if got, err := st.LastRole(ctx, id); err != nil || got != sessionsv1.Role_ROLE_TOOL {
		t.Errorf("the last role is %v (%v), want the tool row", got, err)
	}
	if held, err := st.Deactivate(ctx, id, later.GetId()); err != nil || !held {
		t.Fatalf("the tool row was not deactivated: %v", err)
	}
	if got, err := st.LastRole(ctx, id); err != nil || got != sessionsv1.Role_ROLE_USER {
		t.Errorf("past a system row the last role is %v (%v), want the blank user row", got, err)
	}
	// A session with no row left but a system row, and a session the store does not have, have no last role
	notes := ownedTestSession(t, st)
	if err := st.Append(ctx, notes, plainMessage(sessionsv1.Role_ROLE_SYSTEM, "a system note")); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{notes, "nobody"} {
		if got, err := st.LastRole(ctx, session); err != nil || got != sessionsv1.Role_ROLE_UNSPECIFIED {
			t.Errorf("the session %q has the last role %v (%v), want none", session, got, err)
		}
	}
	if got, err := st.RoleOf(ctx, id, reply.GetId()); err != nil || got != sessionsv1.Role_ROLE_ASSISTANT {
		t.Errorf("the reply has the role %v (%v)", got, err)
	}
	for _, message := range []int64{pull.GetId(), later.GetId(), 999_999} {
		if got, err := st.RoleOf(ctx, id, message); err != nil || got != sessionsv1.Role_ROLE_UNSPECIFIED {
			t.Errorf("the row %d has the role %v (%v), want none", message, got, err)
		}
	}
	if got, err := st.RoleOf(ctx, "nobody", reply.GetId()); err != nil || got != sessionsv1.Role_ROLE_UNSPECIFIED {
		t.Errorf("a session the store does not have gives the row %d the role %v (%v), want none", reply.GetId(), got, err)
	}
	for platform, want := range map[string]bool{"p-1": true, "p-3": true, "p-2": true, "p": false, "p-2\np-3": true, "": false} {
		if got, err := st.HasPlatformID(ctx, id, platform); err != nil || got != want {
			t.Errorf("the platform id %q is held %v (%v), want %v", platform, got, err, want)
		}
	}
	if got, err := st.HasPlatformID(ctx, other, "p-1"); err != nil || got {
		t.Errorf("another session holds the platform id: %v (%v)", got, err)
	}
	var plan []string
	if err := st.readRetrying(ctx, func(db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+hasPlatformQuery, id, "p-1")
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var at, parent, unused int
			var detail string
			if err := rows.Scan(&at, &parent, &unused, &detail); err != nil {
				return err
			}
			plan = append(plan, detail)
		}
		return rows.Err()
	}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(plan, func(step string) bool { return strings.Contains(step, "idx_messages_platform_msg_id") }) {
		t.Errorf("the platform probe reads %v, want idx_messages_platform_msg_id", plan)
	}
	hits, err := st.PullRequests(ctx, []string{id, "", other, id})
	if err != nil {
		t.Fatal(err)
	}
	if want := []sessions.PullHit{{Session: other, Text: pull.GetText()}, {Session: id, Text: later.GetText()}}; !slices.Equal(hits, want) {
		t.Errorf("the pull request rows are %v, want %v", hits, want)
	}
	if hits, err := st.PullRequests(ctx, []string{""}); err != nil || len(hits) != 0 {
		t.Errorf("no session gives the pull request rows %v (%v)", hits, err)
	}

	// A compaction moves the rows stored after its watermark into copies, and a held id of a moved row finds its copy until a rewind takes
	// the copy back
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "summary", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, reply.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if live, err := st.Live(ctx, id, summary.GetId()); err != nil || live != summary.GetId() {
		t.Errorf("an active row resolves to %d (%v), want itself", live, err)
	}
	if live, err := st.Live(ctx, id, first.GetId()); err != nil || live != 0 {
		t.Errorf("a folded row with no active copy resolves to %d (%v)", live, err)
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	copied := messageWithUID(model, second.GetUid())
	if copied == nil || copied.GetId() == second.GetId() {
		t.Fatalf("the compaction left no copy of the second question in %v", rowIDList(model))
	}
	if live, err := st.Live(ctx, id, second.GetId()); err != nil || live != copied.GetId() {
		t.Errorf("a moved row resolves to %d (%v), want its copy %d", live, err, copied.GetId())
	}
	if _, err := st.Rewind(ctx, id, copied.GetId()); err != nil {
		t.Fatal(err)
	}
	for _, message := range []int64{second.GetId(), copied.GetId()} {
		if live, err := st.Live(ctx, id, message); err != nil || live != 0 {
			t.Errorf("after the rewind the row %d resolves to %d (%v)", message, live, err)
		}
	}
	if live, err := st.Live(ctx, other, first.GetId()); err != nil || live != 0 {
		t.Errorf("a row of another session resolves to %d (%v)", live, err)
	}
	if live, err := st.Live(ctx, id, 999_999); err != nil || live != 0 {
		t.Errorf("an unknown row resolves to %d (%v)", live, err)
	}
	// A rewound row still holds its platform id, since the probe reads every visibility
	if got, err := st.HasPlatformID(ctx, id, "p-3"); err != nil || !got {
		t.Errorf("the rewound row's platform id is held %v (%v)", got, err)
	}
}
