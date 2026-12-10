package sessions

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ownedTestSession creates a session that the test's process runs
func ownedTestSession(t *testing.T, st *store) string {
	t.Helper()
	created, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Own(t.Context(), created.GetId()); err != nil {
		t.Fatal(err)
	}
	return created.GetId()
}

func plainMessage(role sessionsv1.Role, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: role, Text: text}
}

func callMessage(id, arguments string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: "terminal", Arguments: arguments}}}
}

func resultMessage(id, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: text, ToolCallId: id, ToolName: "terminal"}
}

func messageUIDList(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetUid()
	}
	return out
}

func rowIDList(list []*sessionsv1.Message) []int64 {
	out := make([]int64, len(list))
	for i, m := range list {
		out[i] = m.GetId()
	}
	return out
}

// messageWithUID returns the message of the list with the uid, nil when the list has none
func messageWithUID(list []*sessionsv1.Message, uid string) *sessionsv1.Message {
	for _, m := range list {
		if m.GetUid() == uid {
			return m
		}
	}
	return nil
}

// shownMessages reads what the user is shown of the session, and fails the test when the SQL form of the shown-row rule picks other rows, in
// another order, than the Go fold that Messages runs, or when Shown counts another number
func shownMessages(t *testing.T, st *store, id string) []*sessionsv1.Message {
	t.Helper()
	ctx := t.Context()
	list, err := st.Messages(ctx, id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	picked, err := pickedBySQL(st, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(picked, rowIDList(list)) {
		t.Errorf("the SQL rule shows the rows %v and the fold the rows %v", picked, rowIDList(list))
	}
	if n, err := st.Shown(ctx, id); err != nil || n != len(list) {
		t.Errorf("Shown counts %d messages (%v), the display reads %d", n, err, len(list))
	}
	return list
}

// pickedBySQL returns the ids of the rows that the SQL form of the shown-row rule keeps in the session, by slot and then id
func pickedBySQL(st *store, id string) ([]int64, error) {
	ctx := context.Background()
	db, done, err := st.read(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	rows, err := db.QueryContext(ctx, `SELECT id FROM messages WHERE session_id = ?`+visible(sessions.Display)+` ORDER BY COALESCE(display_slot, id), id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var picked []int64
	for rows.Next() {
		var row int64
		if err := rows.Scan(&row); err != nil {
			return nil, err
		}
		picked = append(picked, row)
	}
	return picked, rows.Err()
}

// displaySlot reads the display_slot column of a row
func displaySlot(t *testing.T, st *store, row int64) sql.NullInt64 {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var slot sql.NullInt64
	if err := db.QueryRowContext(t.Context(), `SELECT display_slot FROM messages WHERE id = ?`, row).Scan(&slot); err != nil {
		t.Fatal(err)
	}
	return slot
}

// slotWatch remembers the display slot of every row it saw, and fails the test when a later look finds another slot on a row, since no
// write changes a slot after the insert that wrote it
type slotWatch struct {
	t    *testing.T
	st   *store
	seen map[int64]sql.NullInt64
}

func (w *slotWatch) look(step string) {
	w.t.Helper()
	db, done, err := w.st.read(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	defer done()
	rows, err := db.QueryContext(w.t.Context(), `SELECT id, display_slot FROM messages`)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var row int64
		var slot sql.NullInt64
		if err := rows.Scan(&row, &slot); err != nil {
			w.t.Fatal(err)
		}
		if old, seen := w.seen[row]; seen && old != slot {
			w.t.Errorf("%s moved the display slot of row %d from %v to %v", step, row, old, slot)
		}
		w.seen[row] = slot
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
}

// pruneRow rewrites a stored row in place the way a prune does: the twin keeps every column the row had, model-only flag included, archived
// and at the row's place, and then the row takes the new text and becomes model only. It returns the twin's id
func pruneRow(t *testing.T, st *store, row int64, text string) int64 {
	t.Helper()
	var twin int64
	err := st.write(t.Context(), func(tx *sql.Tx) error {
		result, err := tx.ExecContext(t.Context(), `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name,
			effect_disposition, timestamp, token_count, finish_reason, reasoning, failed, payload, active, compacted, summary, api_content, display_kind,
			display_slot, display_metadata, model_only, message_uid, absorbed_message_uids, tool_call_uids, tool_call_uid, platform_message_id, observed,
			admission, once_key)
			SELECT session_id, role, content, tool_calls, tool_call_id, tool_name, effect_disposition, timestamp, token_count, finish_reason, reasoning,
			failed, payload, 0, 1, summary, api_content, display_kind, COALESCE(display_slot, id), display_metadata, model_only, message_uid,
			absorbed_message_uids, tool_call_uids, tool_call_uid, platform_message_id, observed, admission, once_key FROM messages WHERE id = ?`, row)
		if err != nil {
			return err
		}
		if twin, err = result.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.ExecContext(t.Context(), `UPDATE messages SET content = ?, model_only = 1 WHERE id = ?`, text, row)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return twin
}

func revisionOf(t *testing.T, st *store, id string) int64 {
	t.Helper()
	_, _, revision, err := st.TranscriptMark(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

// Of the rows of one uid the user is shown one, at the place of the first row of the uid: the active row before a folded one, and then
// the newer row. A model-only row and a row a rewind took back are never shown. The SQL form and the Go form of the rule agree, the tool
// calls of the display are counted once, and the window around a message runs by place
func TestEachMessageShowsOneRow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	ask, call, after := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), callMessage("call-1", "{}"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "after")
	if err := st.Append(ctx, id, ask, call, after); err != nil {
		t.Fatal(err)
	}
	copyOf := func(change func(m *sessionsv1.Message)) *sessionsv1.Message {
		copied := proto.Clone(call).(*sessionsv1.Message)
		copied.Id, copied.Time = 0, nil
		change(copied)
		return copied
	}
	live := copyOf(func(m *sessionsv1.Message) {})
	modelOnly := copyOf(func(m *sessionsv1.Message) { m.ModelOnly = true })
	takenBack := copyOf(func(m *sessionsv1.Message) { m.Removed = true })
	err := st.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, call.GetId()); err != nil {
			return err
		}
		for _, m := range []*sessionsv1.Message{live, modelOnly, takenBack} {
			if err := insert(ctx, tx, id, m); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if slot := displaySlot(t, st, call.GetId()); slot.Valid {
		t.Errorf("the first row of a uid has the slot %d, want NULL", slot.Int64)
	}
	for _, m := range []*sessionsv1.Message{live, modelOnly, takenBack} {
		if slot := displaySlot(t, st, m.GetId()); !slot.Valid || slot.Int64 != call.GetId() {
			t.Errorf("the copy %d has the slot %v, want the first row %d", m.GetId(), slot, call.GetId())
		}
	}
	if got, want := rowIDList(shownMessages(t, st, id)), []int64{ask.GetId(), live.GetId(), after.GetId()}; !slices.Equal(got, want) {
		t.Errorf("the display shows %v, want the active copy in the call's place: %v", got, want)
	}
	calls, _, err := st.ToolCalls(ctx, []string{id})
	if err != nil || calls["terminal"] != 1 {
		t.Errorf("the display counts the calls %v (%v), want the one call once", calls, err)
	}
	window, err := st.Around(ctx, id, call.GetId(), 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(window.Messages); !slices.Equal(got, []int64{ask.GetId(), call.GetId(), after.GetId()}) || window.Before != 1 || window.After != 1 {
		t.Errorf("the window around the folded call reads %v with %d before and %d after", got, window.Before, window.After)
	}
	if len(window.Start) != 0 || len(window.End) != 0 {
		t.Errorf("a window that covers the session has the bookends %v and %v", rowIDList(window.Start), rowIDList(window.End))
	}
	hidden, err := st.Around(ctx, id, modelOnly.GetId(), 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(hidden.Messages); !slices.Equal(got, []int64{ask.GetId(), after.GetId()}) || hidden.Before != 1 || hidden.After != 1 {
		t.Errorf("the window around a model-only row reads %v, want its neighbours alone", got)
	}
	all, err := placedIn(t, st, id)
	if err != nil {
		t.Fatal(err)
	}
	folded := shown(all, shownFold{})
	if got := rowIDList(placedMessages(folded)); !slices.Equal(got, []int64{ask.GetId(), live.GetId(), after.GetId()}) {
		t.Errorf("the fold over every row shows %v", got)
	}
	// The newest row of the uid was taken back, so a fold that reads taken-back rows hides the message
	if got := rowIDList(placedMessages(shown(all, shownFold{Removed: true}))); !slices.Equal(got, []int64{ask.GetId(), after.GetId()}) {
		t.Errorf("the fold that drops taken-back messages shows %v", got)
	}
	// With the active copy taken back too, the folded call is the one row shown
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0 WHERE id = ?`, live.GetId())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := rowIDList(shownMessages(t, st, id)), []int64{ask.GetId(), call.GetId(), after.GetId()}; !slices.Equal(got, want) {
		t.Errorf("the display shows %v, want the folded call: %v", got, want)
	}
}

func placedIn(t *testing.T, st *store, id string) ([]placedRow, error) {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		return nil, err
	}
	defer done()
	return placedRows(t.Context(), db, `SELECT `+placedColumns+` FROM messages WHERE session_id = ? ORDER BY id`, id)
}

func placedMessages(rows []placedRow) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, len(rows))
	for i, row := range rows {
		out[i] = row.Message
	}
	return out
}

// Over the sessions of a conversation rows are joined by uid: the place of a message is its lowest slot, the row shown is the candidate
// with the greatest active flag and id over every session, and a message whose newest row was taken back shows nothing
func TestShownJoinsSessionsByUID(t *testing.T) {
	t.Parallel()
	row := func(id, slot int64, uid string, state string) placedRow {
		m := &sessionsv1.Message{Id: id, Uid: uid}
		switch state {
		case "folded":
			m.Compacted = true
		case "removed":
			m.Removed = true
		case "model":
			m.ModelOnly = true
		}
		return placedRow{Message: m, Slot: slot}
	}
	rows := []placedRow{
		// The earlier session: a folded message, a message with a model-only shortened row and its folded body, and a message the later
		// session took back
		row(1, 1, "a", "folded"),
		row(2, 2, "b", "model"), row(5, 2, "b", "folded"),
		row(3, 3, "c", "folded"),
		// The later session: a copy of a, a copy of b's shortened row and the body it carries, c taken back, and a new message
		row(10, 10, "a", "active"),
		row(11, 11, "b", "model"), row(12, 11, "b", "folded"),
		row(13, 13, "c", "removed"),
		row(14, 14, "d", "active"),
	}
	folded := shown(rows, shownFold{Removed: true})
	var got [][2]int64
	for _, r := range folded {
		got = append(got, [2]int64{r.Message.GetId(), r.Slot})
	}
	if want := [][2]int64{{10, 1}, {12, 2}, {14, 14}}; !slices.Equal(got, want) {
		t.Errorf("the lineage shows the rows and places %v, want %v", got, want)
	}
	if got := rowIDList(placedMessages(shown(rows, shownFold{}))); !slices.Equal(got, []int64{10, 12, 3, 14}) {
		t.Errorf("without the rows taken back the lineage shows %v", got)
	}
}

// No write moves a display slot after the insert that wrote it, and every read shows each message once at its place: a pruned and a
// twice-pruned message show their original body, compaction copies and moved rows show where the message was first stored, and a clone,
// a rewind, a retraction, a marker cleaning, an export and an import keep all of that
func TestDisplaySlotsSurviveEveryVerb(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	watch := &slotWatch{t: t, st: st, seen: map[int64]sql.NullInt64{}}
	u1, a1 := plainMessage(sessionsv1.Role_ROLE_USER, "first question"), callMessage("call-1", `{"command": "ls"}`)
	t1, a2 := resultMessage("call-1", "long output one"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer one")
	u2, a3 := plainMessage(sessionsv1.Role_ROLE_USER, "second question"), callMessage("call-1", `{"command": "pwd"}`)
	t3, a4 := resultMessage("call-1", "long output two"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "answer two")
	a1.Text = "[terminal]"
	u1.PlatformId, u2.PlatformId, u2.Observed = "p-1", "p-2", true
	order := []*sessionsv1.Message{u1, a1, t1, a2, u2, a3, t3, a4}
	for _, m := range order {
		if err := st.Append(ctx, id, m); err != nil {
			t.Fatal(err)
		}
	}
	watch.look("Append")
	uids := messageUIDList(order)
	if got := messageUIDList(shownMessages(t, st, id)); !slices.Equal(got, uids) {
		t.Fatalf("the appended messages show as %v, want %v", got, uids)
	}

	// A prune keeps the original body on screen, and a second prune of the same row keeps the same body
	twin := pruneRow(t, st, t1.GetId(), "[output pruned]")
	again := pruneRow(t, st, t1.GetId(), "[output pruned again]")
	watch.look("Prune")
	for _, row := range []int64{twin, again} {
		if slot := displaySlot(t, st, row); !slot.Valid || slot.Int64 != t1.GetId() {
			t.Errorf("the twin %d has the slot %v, want the pruned row %d", row, slot, t1.GetId())
		}
	}
	list := shownMessages(t, st, id)
	if got := messageUIDList(list); !slices.Equal(got, uids) {
		t.Errorf("the pruned transcript shows %v, want %v", got, uids)
	}
	if body := messageWithUID(list, t1.GetUid()); body.GetId() != twin || body.GetText() != "long output one" || body.GetToolCallUid() != t1.GetToolCallUid() {
		t.Errorf("the pruned result shows row %d with %q and call uid %q, want its original body", body.GetId(), body.GetText(), body.GetToolCallUid())
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := messageWithUID(model, t1.GetUid()); got.GetId() != t1.GetId() || got.GetText() != "[output pruned again]" {
		t.Errorf("the model reads row %d with %q for the pruned result, want the newest shortened text", got.GetId(), got.GetText())
	}
	window, err := st.Around(ctx, id, twin, 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(window.Messages); !slices.Equal(got, []int64{a1.GetId(), twin, a2.GetId()}) || window.Before != 1 || window.After != 1 {
		t.Errorf("the window around the original body reads %v", got)
	}
	if calls, _, err := st.ToolCalls(ctx, []string{id}); err != nil || calls["terminal"] != 2 {
		t.Errorf("the display counts the calls %v (%v), want 2", calls, err)
	}

	// Compaction folds the first turn and moves the second behind the summary: each moved row keeps its uid, its pairing, its observed flag
	// and the place where it was first stored
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "summary of the first turn", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, a2.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	watch.look("Compact")
	list = shownMessages(t, st, id)
	if got := messageUIDList(list); !slices.Equal(got, uids) {
		t.Errorf("the compacted transcript shows %v, want %v", got, uids)
	}
	if body := messageWithUID(list, t1.GetUid()); body.GetId() != twin {
		t.Errorf("after compaction the pruned result shows row %d, want its original body %d", body.GetId(), twin)
	}
	model, err = st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := messageUIDList(model), []string{summary.GetUid(), u2.GetUid(), a3.GetUid(), t3.GetUid(), a4.GetUid()}; !slices.Equal(got, want) {
		t.Fatalf("the model reads %v after compaction, want %v", got, want)
	}
	for i, original := range []*sessionsv1.Message{u2, a3, t3, a4} {
		moved := model[i+1]
		if slot := displaySlot(t, st, moved.GetId()); !slot.Valid || slot.Int64 != original.GetId() {
			t.Errorf("the moved row %d has the slot %v, want the first row %d", moved.GetId(), slot, original.GetId())
		}
		if shown := messageWithUID(list, original.GetUid()); shown.GetId() != moved.GetId() {
			t.Errorf("the display shows row %d for a moved message, want its live copy %d", shown.GetId(), moved.GetId())
		}
	}
	if moved := model[1]; !moved.GetObserved() {
		t.Error("the moved user message lost its observed flag")
	}
	if moved := model[3]; moved.GetToolCallUid() == "" || moved.GetToolCallUid() != model[2].GetToolCalls()[0].GetUid() ||
		moved.GetToolCallUid() != a3.GetToolCalls()[0].GetUid() {
		t.Errorf("the moved result pairs with %q, want the moved call's uid %q", moved.GetToolCallUid(), a3.GetToolCalls()[0].GetUid())
	}

	// A retraction rewrites the text of every copy and moves no slot
	if _, err := st.Retract(ctx, id, "p-2", "second question, reworded", nil); err != nil {
		t.Fatal(err)
	}
	watch.look("Retract")
	if shown := messageWithUID(shownMessages(t, st, id), u2.GetUid()); shown.GetText() != "second question, reworded" {
		t.Errorf("the retracted message shows %q", shown.GetText())
	}
	// Marker cleaning clears the text of the folded call and moves no slot
	if err := st.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS}, func(string, sessions.Tone) {}); err != nil {
		t.Fatal(err)
	}
	watch.look("Maintain")
	if shown := messageWithUID(shownMessages(t, st, id), a1.GetUid()); shown.GetText() != "" {
		t.Errorf("the cleaned call shows %q", shown.GetText())
	}

	// A clone cut at the second call takes what is shown before that call's place and what the model read before its live row: the pruned
	// pair together, the folded turn, the summary and the moved question, each re-slotted in the clone
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET project_id = 'project-a', billing_mode = 'mode-a' WHERE id = ?`, id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	cut := messageWithUID(shownMessages(t, st, id), a3.GetUid())
	clone, err := st.Branch(ctx, &sessionsv1.BranchRequest{Id: id, Before: cut.GetId(), Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	watch.look("Branch")
	cloned := shownMessages(t, st, clone.GetId())
	if got, want := messageUIDList(cloned), uids[:5]; !slices.Equal(got, want) {
		t.Fatalf("the clone shows %v, want %v", got, want)
	}
	pairedCall := messageWithUID(cloned, a1.GetUid()).GetToolCalls()[0].GetUid()
	if body := messageWithUID(cloned, t1.GetUid()); body.GetText() != "long output one" || body.GetToolCallUid() != pairedCall {
		t.Errorf("the clone shows the pruned result as %q paired with %q", body.GetText(), body.GetToolCallUid())
	}
	if question := messageWithUID(cloned, u2.GetUid()); !question.GetObserved() || question.GetPlatformId() != "" {
		t.Errorf("the cloned question is observed %v with the chat id %q, want observed and on no chat", question.GetObserved(), question.GetPlatformId())
	}
	clonedModel, err := st.Messages(ctx, clone.GetId(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := messageUIDList(clonedModel), []string{summary.GetUid(), u2.GetUid()}; !slices.Equal(got, want) {
		t.Errorf("the clone's model reads %v, want %v", got, want)
	}
	cloneRows, err := placedIn(t, st, clone.GetId())
	if err != nil {
		t.Fatal(err)
	}
	first := map[string]int64{}
	for _, row := range cloneRows {
		uid := row.Message.GetUid()
		if _, seen := first[uid]; !seen {
			first[uid] = row.Message.GetId()
		}
		if slot := displaySlot(t, st, row.Message.GetId()); row.Message.GetId() == first[uid] && slot.Valid || row.Message.GetId() != first[uid] &&
			(!slot.Valid || slot.Int64 != first[uid]) {
			t.Errorf("the clone's row %d has the slot %v, want the clone's first row of its uid %d", row.Message.GetId(), slot, first[uid])
		}
	}
	var fork int64
	var project, billing sql.NullString
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	err = db.QueryRowContext(ctx, `SELECT fork_after_row_id, project_id, billing_mode FROM sessions WHERE id = ?`, clone.GetId()).Scan(&fork, &project,
		&billing)
	done()
	if err != nil {
		t.Fatal(err)
	}
	if last := cloneRows[len(cloneRows)-1].Message.GetId(); fork != last || project.String != "project-a" || billing.String != "mode-a" {
		t.Errorf("the clone has fork_after_row_id %d, project %q and billing mode %q, want %d, project-a and mode-a", fork, project.String,
			billing.String, last)
	}

	// A rewind in the clone takes the question back and leaves the folded turn and the pruned body on screen
	if err := st.Own(ctx, clone.GetId()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Rewind(ctx, clone.GetId(), messageWithUID(cloned, u2.GetUid()).GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Rewind")
	if got, want := messageUIDList(shownMessages(t, st, clone.GetId())), uids[:4]; !slices.Equal(got, want) {
		t.Errorf("the rewound clone shows %v, want %v", got, want)
	}

	// An export read back into another store shows the same messages, and the uids, the pairing and the observed flag survive it
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	restored := restoredBackup(t, data)
	other, _ := openTestStore(t, t.TempDir())
	imported, err := other.Import(ctx, "default", restored)
	if err != nil || !slices.Equal(imported.GetIds(), []string{id}) {
		t.Fatalf("the import stored %v: %v", imported.GetIds(), err)
	}
	before, after := shownMessages(t, st, id), shownMessages(t, other, id)
	if !slices.Equal(messageUIDList(after), messageUIDList(before)) {
		t.Fatalf("the imported session shows %v, want %v", messageUIDList(after), messageUIDList(before))
	}
	for i, m := range before {
		got := after[i]
		var calls, want []string
		for _, call := range got.GetToolCalls() {
			calls = append(calls, call.GetUid())
		}
		for _, call := range m.GetToolCalls() {
			want = append(want, call.GetUid())
		}
		if got.GetText() != m.GetText() || got.GetToolCallUid() != m.GetToolCallUid() || got.GetObserved() != m.GetObserved() ||
			!slices.Equal(calls, want) || got.GetCompacted() != m.GetCompacted() {
			t.Errorf("the imported message %s reads %v, want %v", m.GetUid(), got, m)
		}
	}

	// Deleting the clone takes its rows with it and moves no slot of the source
	if _, err := st.Delete(ctx, clone.GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Delete")
	if rows, err := placedIn(t, st, clone.GetId()); err != nil || len(rows) != 0 {
		t.Errorf("the deleted clone keeps %d rows (%v)", len(rows), err)
	}

	// A rewind goes by place for the folded rows: back to a message after a pruned one it leaves the pruned message's body on screen, and
	// back to a message before it it hides the body the twin shows together with the shortened row, so the message never stays half on
	// screen
	pruned := ownedTestSession(t, st)
	ask, call, result := plainMessage(sessionsv1.Role_ROLE_USER, "run it"), callMessage("call-9", "{}"), resultMessage("call-9", "long output")
	reply, next := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "done"), plainMessage(sessionsv1.Role_ROLE_USER, "next")
	if err := st.Append(ctx, pruned, ask, call, result, reply, next); err != nil {
		t.Fatal(err)
	}
	body := pruneRow(t, st, result.GetId(), "[output pruned]")
	watch.look("Prune")
	if _, err := st.Rewind(ctx, pruned, next.GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Rewind")
	if got, want := rowIDList(shownMessages(t, st, pruned)), []int64{ask.GetId(), call.GetId(), body, reply.GetId()}; !slices.Equal(got, want) {
		t.Errorf("a rewind past the pruned message shows %v, want %v", got, want)
	}
	if _, err := st.Rewind(ctx, pruned, ask.GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Rewind")
	if got := shownMessages(t, st, pruned); len(got) != 0 {
		t.Errorf("a rewind to the first message still shows %v", rowIDList(got))
	}
	if rows, err := placedIn(t, st, pruned); err != nil || len(rows) != 6 || slices.ContainsFunc(rows, func(row placedRow) bool {
		return !row.Message.GetRemoved()
	}) {
		t.Errorf("the rewound rows are not all kept as taken back (%v)", err)
	}
}

// A continuation carries the rows the model reads with their model-only flags, and for a model-only shortened row the body the user was
// shown, so the continuation alone shows every message it carries, the pruned one with its original body
func TestContinuationShowsWhatItCarries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	watch := &slotWatch{t: t, st: st, seen: map[int64]sql.NullInt64{}}
	ask, call, result, reply := plainMessage(sessionsv1.Role_ROLE_USER, "ask"), callMessage("call-1", "{}"), resultMessage("call-1", "long output"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "reply")
	if err := st.Append(ctx, id, ask, call, result, reply); err != nil {
		t.Fatal(err)
	}
	pruneRow(t, st, result.GetId(), "[output pruned]")
	watch.look("Prune")
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	carried := make([]*sessionsv1.Message, len(model))
	for i, m := range model {
		carried[i] = proto.Clone(m).(*sessionsv1.Message)
		carried[i].Id, carried[i].Time = 0, nil
	}
	child, err := st.Continue(ctx, id, revisionOf(t, st, id), &sessionsv1.Session{}, carried)
	if err != nil {
		t.Fatal(err)
	}
	watch.look("Continue")
	list := shownMessages(t, st, child.GetId())
	if got, want := messageUIDList(list), messageUIDList([]*sessionsv1.Message{ask, call, result, reply}); !slices.Equal(got, want) {
		t.Fatalf("the continuation shows %v, want %v", got, want)
	}
	if body := messageWithUID(list, result.GetUid()); body.GetText() != "long output" || body.GetModelOnly() {
		t.Errorf("the continuation shows the pruned result as %q (model only %v), want its original body", body.GetText(), body.GetModelOnly())
	}
	childModel, err := st.Messages(ctx, child.GetId(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if shortened := messageWithUID(childModel, result.GetUid()); shortened.GetText() != "[output pruned]" || !shortened.GetModelOnly() {
		t.Errorf("the continuation's model reads the pruned result as %q (model only %v), want the shortened text", shortened.GetText(),
			shortened.GetModelOnly())
	}
}

// compactShortened compacts the session in place the way the agent stores a compaction: a new summary for the model, then a copy for the
// model alone of every message the model reads but the summaries, each tool result carried with the short text and the arguments of each
// tool call shortened
func compactShortened(t *testing.T, st *store, id, summary, short string) {
	t.Helper()
	model, err := st.Messages(t.Context(), id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	list := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: summary, Summary: true, ModelOnly: true}}
	for _, m := range model {
		if m.GetSummary() {
			continue
		}
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id, copied.ModelOnly = 0, true
		if copied.GetRole() == sessionsv1.Role_ROLE_TOOL {
			copied.Text = short
		}
		for _, call := range copied.GetToolCalls() {
			call.Arguments = `{"value": "short"}`
		}
		list = append(list, copied)
	}
	if err := st.Compact(t.Context(), id, model[len(model)-1].GetId(), revisionOf(t, st, id), list, nil, nil); err != nil {
		t.Fatal(err)
	}
}

// displayToolTexts returns the texts of the tool results of the list, in its order
func displayToolTexts(list []*sessionsv1.Message) []string {
	var out []string
	for _, m := range list {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			out = append(out, m.GetText())
		}
	}
	return out
}

// A compaction that carries a tool result forward as a shortened copy for the model, with the arguments of its call shortened too, leaves
// every display read showing the result once, as its archived original, and the call once with its original arguments, also when a later
// compaction carries the copies again and when a prune shortens the carried copy once more. The model reads the shortened copy, which keeps
// what the original carries for the user and the pairing with its call, and an export keeps the whole result (upstream
// test_compacted_tool_display_contract.py test_a_compacted_tool_result_is_displayed_once_as_its_archived_original, once and carried-again,
// and test_display_dedupe_pruned_tool_payload.py test_pruned_tool_payload_keeps_one_display_identity)
func TestCompactedToolResultShowsOnceAsItsOriginal(t *testing.T) {
	t.Parallel()
	full, short := strings.Repeat("FULL ", 1000), "[read_file] pruned output"
	arguments := fmt.Sprintf(`{"value": %q}`, strings.Repeat("L", 4000))
	for _, generations := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d compactions", generations), func(t *testing.T) {
			ctx := t.Context()
			st, _ := openTestStore(t, t.TempDir())
			id := ownedTestSession(t, st)
			call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Earlier progress",
				ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "read_file", Arguments: arguments}}}
			result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: full, ToolCallId: "call-1", ToolName: "read_file", Shown: "1000 lines"}
			later := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "Later answer")
			if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "read it"), call, result, later); err != nil {
				t.Fatal(err)
			}
			for generation := 1; generation <= generations; generation++ {
				compactShortened(t, st, id, fmt.Sprintf("summary %d", generation), short)
			}
			check := func(step string) {
				t.Helper()
				display := shownMessages(t, st, id)
				if got := displayToolTexts(display); !slices.Equal(got, []string{full}) {
					t.Errorf("after %s the display shows the tool results %d times, want the original once", step, len(got))
				}
				var replies []string
				for _, m := range display {
					if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
						replies = append(replies, m.GetText())
					}
				}
				if !slices.Equal(replies, []string{"Earlier progress", "Later answer"}) {
					t.Errorf("after %s the display shows the replies %q", step, replies)
				}
				if calls := messageWithUID(display, call.GetUid()).GetToolCalls(); len(calls) != 1 || calls[0].GetArguments() != arguments {
					t.Errorf("after %s the display shows the calls %.80v, want the call with its original arguments", step, calls)
				}
				window, err := st.Around(ctx, id, result.GetId(), 5, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got := displayToolTexts(window.Messages); !slices.Equal(got, []string{full}) {
					t.Errorf("after %s the window around the result shows the tool results %d times", step, len(got))
				}
			}
			check("the compaction")
			model, err := st.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			if got := displayToolTexts(model); !slices.Equal(got, []string{short}) {
				t.Fatalf("the model reads the tool results %q, want the shortened text once", got)
			}
			carried, calls := messageWithUID(model, result.GetUid()), messageWithUID(model, call.GetUid()).GetToolCalls()
			if carried.GetShown() != "1000 lines" || carried.GetToolCallUid() == "" || carried.GetToolCallUid() != result.GetToolCallUid() ||
				len(calls) != 1 || calls[0].GetUid() != carried.GetToolCallUid() {
				t.Errorf("the carried result keeps %q for the user and pairs with %q, want %q", carried.GetShown(), carried.GetToolCallUid(),
					result.GetToolCallUid())
			}
			// A prune of the carried copy leaves a twin for the model alone at the result's place and changes nothing on screen
			twin := pruneRow(t, st, carried.GetId(), "[pruned again]")
			if slot := displaySlot(t, st, twin); !slot.Valid || slot.Int64 != result.GetId() {
				t.Errorf("the twin of the carried copy has the slot %v, want the result's %d", slot, result.GetId())
			}
			check("the prune")
			transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
			if err != nil || len(transcripts) != 1 {
				t.Fatalf("the export holds %d sessions: %v", len(transcripts), err)
			}
			if !slices.Contains(displayToolTexts(transcripts[0].GetMessages()), full) {
				t.Error("the export lost the whole tool result")
			}
		})
	}
}

// Shown counts each message once and equals the number of messages the display reads: six for a dialogue of six, the same six after a
// compaction that folds the dialogue and carries the last answer forward as a copy the user is shown, at the place of the answer, and none
// for a session the store does not hold (upstream test_message_verbs_contract.py test_display_count_counts_each_logical_message_once)
func TestShownCountsEachMessageOnce(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	texts := []string{"u1", "a1", "u2", "a2", "u3", "a3"}
	var dialogue []*sessionsv1.Message
	for i, text := range texts {
		role := sessionsv1.Role_ROLE_USER
		if i%2 == 1 {
			role = sessionsv1.Role_ROLE_ASSISTANT
		}
		dialogue = append(dialogue, plainMessage(role, text))
	}
	if err := st.Append(ctx, id, dialogue...); err != nil {
		t.Fatal(err)
	}
	if got := len(shownMessages(t, st, id)); got != len(texts) {
		t.Fatalf("the dialogue shows %d messages, want %d", got, len(texts))
	}
	last := proto.Clone(dialogue[5]).(*sessionsv1.Message)
	last.Id = 0
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "SUMMARY", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, dialogue[5].GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary, last}, nil, nil); err != nil {
		t.Fatal(err)
	}
	display := shownMessages(t, st, id)
	var got []string
	for _, m := range display {
		got = append(got, m.GetText())
	}
	if !slices.Equal(got, texts) || display[5].GetId() != last.GetId() {
		t.Errorf("after the compaction the display shows %q with row %d last, want %q with the carried copy %d", got, display[5].GetId(), texts,
			last.GetId())
	}
	if n, err := st.Shown(ctx, "no-such-session"); err != nil || n != 0 {
		t.Errorf("a session the store does not hold shows %d messages (%v)", n, err)
	}
}

// A copy of a tool-calling reply is the same message as its original by its uid, whatever its arguments say: over a conversation the
// continuation's copy, with the arguments as they were, in another key order or shortened, folds into the parent's reply, and no message
// is shown by the parent alone. Two replies whose calls have no id and one time stay two messages (upstream
// test_lineage_display_identity_parity.py test_ancestor_display_identity_folds_tool_call_copies_by_call_id, identical and reordered-keys,
// and test_display_dedupe_pruned_tool_payload.py test_distinct_idless_assistant_calls_are_not_merged)
func TestACallCopyFoldsByUIDAcrossAContinuation(t *testing.T) {
	t.Parallel()
	original := `{"path": "a", "limit": 1}`
	for _, arguments := range []string{original, `{"limit": 1, "path": "a"}`, `{"path": "short"}`} {
		t.Run(arguments, func(t *testing.T) {
			ctx := t.Context()
			st, _ := openTestStore(t, t.TempDir())
			parent := ownedTestSession(t, st)
			at := timestamppb.New(time.Unix(40, 125_000_000))
			ask := plainMessage(sessionsv1.Role_ROLE_USER, "ask")
			reply := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "answer", Time: at,
				ToolCalls: []*sessionsv1.ToolCall{{Id: "call", Name: "f", Arguments: original}}}
			if err := st.Append(ctx, parent, ask, reply); err != nil {
				t.Fatal(err)
			}
			model, err := st.Messages(ctx, parent, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			carried := make([]*sessionsv1.Message, len(model))
			for i, m := range model {
				carried[i] = proto.Clone(m).(*sessionsv1.Message)
				carried[i].Id = 0
			}
			carried[1].ToolCalls[0].Arguments = arguments
			child, err := st.Continue(ctx, parent, revisionOf(t, st, parent), &sessionsv1.Session{}, carried)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := placedIn(t, st, parent)
			if err != nil {
				t.Fatal(err)
			}
			childRows, err := placedIn(t, st, child.GetId())
			if err != nil {
				t.Fatal(err)
			}
			own := map[int64]bool{}
			for _, row := range childRows {
				own[row.Message.GetId()] = true
			}
			folded := shown(append(rows, childRows...), shownFold{Removed: true})
			if got := messageUIDList(placedMessages(folded)); !slices.Equal(got, []string{ask.GetUid(), reply.GetUid()}) {
				t.Fatalf("the conversation shows the messages %q, want the ask and the reply once each", got)
			}
			for _, row := range folded {
				if !own[row.Message.GetId()] {
					t.Errorf("the parent alone shows the row %d of the message %s", row.Message.GetId(), row.Message.GetUid())
				}
			}
			if calls := folded[1].Message.GetToolCalls(); len(calls) != 1 || calls[0].GetArguments() != arguments ||
				calls[0].GetUid() != reply.GetToolCalls()[0].GetUid() {
				t.Errorf("the reply shows the calls %v, want the call with the arguments %s and the uid of the original", calls, arguments)
			}
		})
	}
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	at := timestamppb.New(time.Unix(1_700_000_000, 0))
	var replies []*sessionsv1.Message
	for _, value := range []string{"a", "b"} {
		replies = append(replies, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "working", Time: at,
			ToolCalls: []*sessionsv1.ToolCall{{Name: "demo_tool", Arguments: fmt.Sprintf(`{"q": %q}`, value)}}})
	}
	if err := st.Append(ctx, id, replies...); err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, rowIDList(replies)) {
		t.Errorf("two replies with calls without an id show as the rows %v, want %v", got, rowIDList(replies))
	}
}

// A steer row that holds the text and the time of the turn's prompt is a message of its own: the prompt shows once at its place, each
// steer row and the words typed after them at theirs, and an in-place compaction keeps that. The slot of a row is the slot of its uid, so
// no steer row shares the place of the prompt (upstream test_steer_sidecar_display_identity.py
// test_an_overwritten_steer_is_keyed_on_its_steer_text)
func TestASteerRowIsItsOwnMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	at := timestamppb.New(time.Unix(109, 0))
	prompt := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "prompt", Time: at}
	list := []*sessionsv1.Message{prompt}
	for _, words := range []string{"keep going", "still there?"} {
		list = append(list, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "prompt", Time: at, Display: "steer",
			Sent: "[OUT-OF-BAND USER MESSAGE: " + words + "]"})
	}
	list = append(list, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "keep going", Time: at})
	if err := st.Append(ctx, id, list...); err != nil {
		t.Fatal(err)
	}
	for _, m := range list {
		if slot := displaySlot(t, st, m.GetId()); slot.Valid {
			t.Errorf("the row %d has the slot %d, want its own place", m.GetId(), slot.Int64)
		}
	}
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, rowIDList(list)) {
		t.Errorf("the prompt and the steer rows show as the rows %v, want %v", got, rowIDList(list))
	}
	compactShortened(t, st, id, "summary", "")
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, rowIDList(list)) {
		t.Errorf("after a compaction the prompt and the steer rows show as the rows %v, want %v", got, rowIDList(list))
	}
}
