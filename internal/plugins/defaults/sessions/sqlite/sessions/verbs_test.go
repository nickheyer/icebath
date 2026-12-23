package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// rowsTexts extracts the Text field from each message.
func rowsTexts(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetText()
	}
	return out
}

// rowsAll returns all session rows across every visibility level in ID order.
func rowsAll(t *testing.T, st *store, id string) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Messages(t.Context(), id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// rowsCounts returns the cached message and tool call counts for a session.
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

// rowsExec runs a SQL statement inside a store write transaction.
func rowsExec(t *testing.T, st *store, text string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), text, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// Replace replaces the active transcript and updates counts across ReplaceAll, ReplaceArchive, and ReplaceLive modes.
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
		t.Errorf("after ReplaceAll: stored rows = %v, want [new-user]", got)
	}
	if messages, calls := rowsCounts(t, st, all); messages != 1 || calls != 0 {
		t.Errorf("after ReplaceAll: counts = (%d messages, %d calls), want (1, 0)", messages, calls)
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
		t.Errorf("after ReplaceArchive: model texts = %v, IDs = %v, want IDs %v", got, rowIDList(model), rowIDList(replacement))
	}
	everything := rowsAll(t, st, archive)
	if got := rowsTexts(everything); !slices.Equal(got, []string{"old-user", "old-assistant", "new-user", "new-assistant"}) ||
		!everything[0].GetRemoved() || !everything[1].GetRemoved() {
		t.Errorf("after ReplaceArchive: rows = %v, removed = (%v, %v)", got, everything[0].GetRemoved(), everything[1].GetRemoved())
	}
	if messages, calls := rowsCounts(t, st, archive); messages != 2 || calls != 2 {
		t.Errorf("after ReplaceArchive: counts = (%d messages, %d calls), want (2, 2)", messages, calls)
	}

	live := seed()
	if err := st.Replace(ctx, live, sessions.ReplaceArchive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "gen-2")}); err != nil {
		t.Fatal(err)
	}
	if err := st.Replace(ctx, live, sessions.ReplaceLive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "gen-3")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(rowsAll(t, st, live)); !slices.Equal(got, []string{"old-user", "old-assistant", "gen-3"}) {
		t.Errorf("after ReplaceLive: stored rows = %v, want [old-user old-assistant gen-3]", got)
	}
	if err := st.Replace(ctx, live, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "gen-4")}); err != nil {
		t.Fatal(err)
	}
	if got := rowsTexts(rowsAll(t, st, live)); !slices.Equal(got, []string{"gen-4"}) {
		t.Errorf("after ReplaceAll: stored rows = %v, want [gen-4]", got)
	}

	// Empty replacement clears all active rows.
	if err := st.Replace(ctx, live, sessions.ReplaceArchive, false, nil); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, live); err != nil || len(ids) != 0 {
		t.Errorf("after empty replacement: active IDs = %v (%v), want empty", ids, err)
	}
}

// ReplaceArchive preserves matching prefix rows, keeps compacted rows folded, rewinds divergent rows, and shifts notices backward.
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
	if err := st.Note(ctx, id, liveReply.GetId(), "notice after live reply"); err != nil {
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
		t.Errorf("repeated summary got (id=%d, uid=%q, version=%q), want stored (%d, %q, %q)", again.GetId(), again.GetUid(),
			again.GetVersion(), stored.GetId(), stored.GetUid(), stored.GetVersion())
	}
	after, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(after); !slices.Equal(got, []int64{stored.GetId(), edited.GetId()}) {
		t.Errorf("model messages = %v, want [%d %d]", got, stored.GetId(), edited.GetId())
	}
	for _, m := range rowsAll(t, st, id) {
		switch m.GetId() {
		case oldUser.GetId(), oldReply.GetId():
			if !m.GetCompacted() {
				t.Errorf("compacted row %q lost compacted flag", m.GetText())
			}
		case liveUser.GetId(), liveReply.GetId():
			if !m.GetRemoved() {
				t.Errorf("divergent row %q was not rewound", m.GetText())
			}
		}
	}
	if got := rowsTexts(shownMessages(t, st, id)); !slices.Equal(got, []string{"old-u", "old-a", "edited-u"}) {
		t.Errorf("shown messages = %v, want [old-u old-a edited-u]", got)
	}
	if messages, _ := rowsCounts(t, st, id); messages != 2 {
		t.Errorf("message count = %d, want 2", messages)
	}
	notes, err := st.Notes(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].After != liveUser.GetId()-1 {
		t.Errorf("notes = %v, want single note after %d", notes, liveUser.GetId()-1)
	}
}

// Replace validates leases, locks, compression state, ownership, existence, nil messages, and modes before writing.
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
			t.Errorf("%s left rows = %v, want %v", what, got, before)
		}
	}
	edit := func() []*sessionsv1.Message {
		return []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "edited")}
	}

	if won, err := st.Coordination().TryTurnLease(ctx, id, "live-turn", time.Minute, time.Second); err != nil || !won {
		t.Fatalf("TryTurnLease failed: %v", err)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, edit()); !errors.Is(err, fault.ErrTurnLeaseLost) ||
		!strings.Contains(err.Error(), "A turn is running") {
		t.Fatalf("guarded Replace under active turn lease returned %v, want ErrTurnLeaseLost", err)
	}
	unchanged("refused Replace")
	if expiry, err := st.Coordination().TurnLeaseExpiry(ctx, id, "live-turn"); err != nil || expiry.IsZero() {
		t.Errorf("refusal revoked holder turn lease: expiry=%v, err=%v", expiry, err)
	}
	if err := st.Coordination().ReleaseTurnLease(ctx, id, "live-turn"); err != nil {
		t.Fatal(err)
	}
	if won, err := st.Coordination().TryCompressionLock(ctx, id, "compressor", time.Minute); err != nil || !won {
		t.Fatalf("TryCompressionLock failed: %v", err)
	}
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, true, edit()); !errors.Is(err, fault.ErrCompressionInProgress) {
		t.Fatalf("guarded Replace under active compression lock returned %v, want ErrCompressionInProgress", err)
	}
	unchanged("compression lock refusal")
	// Unguarded Replace skips lease and lock checks.
	unguarded := edit()
	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, unguarded); err != nil {
		t.Fatal(err)
	}
	if ids, err := st.ActiveIDs(ctx, id); err != nil || !slices.Equal(ids, rowIDList(unguarded)) {
		t.Errorf("unguarded Replace active IDs = %v (%v), want %v", ids, err, rowIDList(unguarded))
	}
	before = rowIDList(rowsAll(t, st, id))

	if err := st.Replace(ctx, id, sessions.ReplaceArchive, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "x"), nil}); err == nil {
		t.Error("Replace stored nil message")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Errorf("Replace with nil message returned %v, want ReasonInvalidParams", err)
	}
	if refusal, ok := fault.Refused(st.Replace(ctx, id, sessions.ReplaceMode(9), false, edit())); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Error("Replace with unknown mode was not refused as invalid_params")
	}
	unchanged("invalid replacement")
	if err := st.Coordination().ReleaseCompressionLock(ctx, id, "compressor"); err != nil {
		t.Fatal(err)
	}

	rowsExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	for _, guard := range []bool{false, true} {
		var closed *fault.CompressionClosed
		if err := st.Replace(ctx, id, sessions.ReplaceArchive, guard, edit()); !errors.As(err, &closed) || closed.Session != id || closed.Tip != id {
			t.Errorf("Replace on compression-ended session returned %v, want CompressionClosed", err)
		}
	}
	unchanged("ended session")

	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Replace(ctx, created.GetId(), sessions.ReplaceAll, false, edit()); !errors.Is(err, sessions.ErrNotOwned) {
		t.Errorf("Replace on unowned session returned %v, want ErrNotOwned", err)
	}
	if err := st.Replace(ctx, "missing", sessions.ReplaceAll, false, edit()); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("Replace on missing session returned %v, want ErrNotFound", err)
	}
}

// ReplaceLive deletes active rows of pruned messages while preserving and reslotting their archived twins.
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
		t.Errorf("archived twin kept display slot %d after active deletion", slot.Int64)
	}
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, []int64{twin}) {
		t.Errorf("shown IDs = %v, want [%d]", got, twin)
	}
	again := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "[pruned]", ToolCallId: "call-1", ToolName: "terminal", Uid: result.GetUid(),
		ModelOnly: true}
	if err := st.Replace(ctx, id, sessions.ReplaceLive, false, []*sessionsv1.Message{again}); err != nil {
		t.Fatal(err)
	}
	if slot := displaySlot(t, st, again.GetId()); !slot.Valid || slot.Int64 != twin {
		t.Errorf("reinserted message display slot = %v, want %d", slot, twin)
	}
	shown := shownMessages(t, st, id)
	if got := rowIDList(shown); !slices.Equal(got, []int64{twin}) || shown[0].GetText() != "long output" {
		t.Errorf("shown IDs = %v, want [%d]", got, twin)
	}
}

// Empty deletes all rows and reactions, resets counts, ignores guards, preserves notices, and ignores missing sessions.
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
		t.Errorf("emptied session still contains %v", rowsTexts(got))
	}
	if messages, calls := rowsCounts(t, st, id); messages != 0 || calls != 0 {
		t.Errorf("emptied session counts = (%d messages, %d calls), want (0, 0)", messages, calls)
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
		t.Errorf("emptied session has %d reactions and end_reason %q", reactions, reason)
	}
	notes, err := st.Notes(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].After != ask.GetId()-1 {
		t.Errorf("notes = %v, want single note after %d", notes, ask.GetId()-1)
	}
	if err := st.Empty(ctx, "missing"); err != nil {
		t.Errorf("Empty on missing session returned %v", err)
	}
	if _, err := st.Get(ctx, "missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("Empty created missing session: %v", err)
	}
}

// Row read helpers query active rows (except HasPlatformID across all visibilities and PullRequests across all sessions oldest-first).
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
		t.Errorf("ActiveIDs = %v (%v), want %v", ids, err, rowIDList(all))
	}
	if ids, err := st.ActiveIDs(ctx, "nobody"); err != nil || len(ids) != 0 {
		t.Errorf("missing session ActiveIDs = %v (%v), want empty", ids, err)
	}
	if last, err := st.Watermark(ctx, id); err != nil || last != later.GetId() {
		t.Errorf("Watermark = %d (%v), want %d", last, err, later.GetId())
	}
	if last, err := st.Watermark(ctx, "nobody"); err != nil || last != 0 {
		t.Errorf("missing session Watermark = %d (%v), want 0", last, err)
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
			t.Errorf("LatestRow(%v, %d, %v) = %d (%v), want %d", c.role, c.offset, c.text, got, err, c.want)
		}
	}
	if got, err := st.LatestRow(ctx, "nobody", sessionsv1.Role_ROLE_USER, 0, true); err != nil || got != 0 {
		t.Errorf("missing session LatestRow = %d (%v), want 0", got, err)
	}
	if got, err := st.LastRole(ctx, id); err != nil || got != sessionsv1.Role_ROLE_TOOL {
		t.Errorf("LastRole = %v (%v), want ROLE_TOOL", got, err)
	}
	if held, err := st.Deactivate(ctx, id, later.GetId()); err != nil || !held {
		t.Fatalf("Deactivate failed: %v", err)
	}
	if got, err := st.LastRole(ctx, id); err != nil || got != sessionsv1.Role_ROLE_USER {
		t.Errorf("LastRole skipping system = %v (%v), want ROLE_USER", got, err)
	}
	// Sessions with only system rows or missing sessions return ROLE_UNSPECIFIED.
	notes := ownedTestSession(t, st)
	if err := st.Append(ctx, notes, plainMessage(sessionsv1.Role_ROLE_SYSTEM, "system note")); err != nil {
		t.Fatal(err)
	}
	for _, session := range []string{notes, "nobody"} {
		if got, err := st.LastRole(ctx, session); err != nil || got != sessionsv1.Role_ROLE_UNSPECIFIED {
			t.Errorf("LastRole(%q) = %v (%v), want ROLE_UNSPECIFIED", session, got, err)
		}
	}
	if got, err := st.RoleOf(ctx, id, reply.GetId()); err != nil || got != sessionsv1.Role_ROLE_ASSISTANT {
		t.Errorf("RoleOf = %v (%v), want ROLE_ASSISTANT", got, err)
	}
	for _, message := range []int64{pull.GetId(), later.GetId(), 999_999} {
		if got, err := st.RoleOf(ctx, id, message); err != nil || got != sessionsv1.Role_ROLE_UNSPECIFIED {
			t.Errorf("RoleOf(%d) = %v (%v), want ROLE_UNSPECIFIED", message, got, err)
		}
	}
	if got, err := st.RoleOf(ctx, "nobody", reply.GetId()); err != nil || got != sessionsv1.Role_ROLE_UNSPECIFIED {
		t.Errorf("RoleOf on missing session = %v (%v), want ROLE_UNSPECIFIED", got, err)
	}
	for platform, want := range map[string]bool{"p-1": true, "p-3": true, "p-2": true, "p": false, "p-2\np-3": true, "": false} {
		if got, err := st.HasPlatformID(ctx, id, platform); err != nil || got != want {
			t.Errorf("HasPlatformID(%q) = %v (%v), want %v", platform, got, err, want)
		}
	}
	if got, err := st.HasPlatformID(ctx, other, "p-1"); err != nil || got {
		t.Errorf("HasPlatformID matched different session: %v (%v)", got, err)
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
		t.Errorf("platform query plan = %v, want idx_messages_platform_msg_id", plan)
	}
	hits, err := st.PullRequests(ctx, []string{id, "", other, id})
	if err != nil {
		t.Fatal(err)
	}
	if want := []sessions.PullHit{{Session: other, Text: pull.GetText()}, {Session: id, Text: later.GetText()}}; !slices.Equal(hits, want) {
		t.Errorf("PullRequests = %v, want %v", hits, want)
	}
	if hits, err := st.PullRequests(ctx, []string{""}); err != nil || len(hits) != 0 {
		t.Errorf("PullRequests for empty ID = %v (%v), want empty", hits, err)
	}

	// Compaction creates active copies for post-watermark rows; Live resolves old IDs to copies until rewound.
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "summary", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, reply.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if live, err := st.Live(ctx, id, summary.GetId()); err != nil || live != summary.GetId() {
		t.Errorf("Live(summary) = %d (%v), want %d", live, err, summary.GetId())
	}
	if live, err := st.Live(ctx, id, first.GetId()); err != nil || live != 0 {
		t.Errorf("Live(compacted row) = %d (%v), want 0", live, err)
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	copied := messageWithUID(model, second.GetUid())
	if copied == nil || copied.GetId() == second.GetId() {
		t.Fatalf("compaction produced no new copy for second question in %v", rowIDList(model))
	}
	if live, err := st.Live(ctx, id, second.GetId()); err != nil || live != copied.GetId() {
		t.Errorf("Live(moved row) = %d (%v), want %d", live, err, copied.GetId())
	}
	if _, err := st.Rewind(ctx, id, copied.GetId()); err != nil {
		t.Fatal(err)
	}
	for _, message := range []int64{second.GetId(), copied.GetId()} {
		if live, err := st.Live(ctx, id, message); err != nil || live != 0 {
			t.Errorf("Live(%d) after rewind = %d (%v), want 0", message, live, err)
		}
	}
	if live, err := st.Live(ctx, other, first.GetId()); err != nil || live != 0 {
		t.Errorf("Live on wrong session = %d (%v), want 0", live, err)
	}
	if live, err := st.Live(ctx, id, 999_999); err != nil || live != 0 {
		t.Errorf("Live on unknown row = %d (%v), want 0", live, err)
	}
	// HasPlatformID matches all visibilities, including rewound rows.
	if got, err := st.HasPlatformID(ctx, id, "p-3"); err != nil || !got {
		t.Errorf("HasPlatformID on rewound row = %v (%v), want true", got, err)
	}
}
