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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// ownedTestSession creates a session owned by the test process.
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

// messageWithUID returns the first message in list matching uid, or nil if absent.
func messageWithUID(list []*sessionsv1.Message, uid string) *sessionsv1.Message {
	for _, m := range list {
		if m.GetUid() == uid {
			return m
		}
	}
	return nil
}

// shownMessages reads visible session messages and verifies the SQL shown-row rule agrees with the Go fold order and Shown count.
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
		t.Errorf("SQL rule shows rows %v, Go fold shows %v", picked, rowIDList(list))
	}
	if n, err := st.Shown(ctx, id); err != nil || n != len(list) {
		t.Errorf("Shown returned %d (%v), display count is %d", n, err, len(list))
	}
	return list
}

// pickedBySQL returns row IDs selected by the SQL shown-row predicate ordered by display slot then ID.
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

// displaySlot queries the display_slot column for row.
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

// slotWatch records display slots across operations and fails the test if any row's slot changes after insertion.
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
			w.t.Errorf("%s moved display_slot of row %d from %v to %v", step, row, old, slot)
		}
		w.seen[row] = slot
	}
	if err := rows.Err(); err != nil {
		w.t.Fatal(err)
	}
}

// pruneRow clones a row as an archived twin at the same display slot, then rewrites the original as model-only text; returns the twin ID.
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

// Display deduplicates rows sharing a message_uid at the first row's slot (active over folded, then newest ID), hides model-only/rewound
// rows, counts displayed tool calls once, and windows around display slots.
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
		t.Errorf("first row of uid has slot %d, want NULL", slot.Int64)
	}
	for _, m := range []*sessionsv1.Message{live, modelOnly, takenBack} {
		if slot := displaySlot(t, st, m.GetId()); !slot.Valid || slot.Int64 != call.GetId() {
			t.Errorf("copy %d has slot %v, want first row %d", m.GetId(), slot, call.GetId())
		}
	}
	if got, want := rowIDList(shownMessages(t, st, id)), []int64{ask.GetId(), live.GetId(), after.GetId()}; !slices.Equal(got, want) {
		t.Errorf("display shows %v, want active copy at call slot %v", got, want)
	}
	calls, _, err := st.ToolCalls(ctx, []string{id})
	if err != nil || calls["terminal"] != 1 {
		t.Errorf("ToolCalls = %v (%v), want 1 call", calls, err)
	}
	window, err := st.Around(ctx, id, call.GetId(), 1, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(window.Messages); !slices.Equal(got, []int64{ask.GetId(), call.GetId(), after.GetId()}) || window.Before != 1 || window.After != 1 {
		t.Errorf("window around folded call = %v (before=%d, after=%d)", got, window.Before, window.After)
	}
	if len(window.Start) != 0 || len(window.End) != 0 {
		t.Errorf("full-session window bookends = %v and %v", rowIDList(window.Start), rowIDList(window.End))
	}
	hidden, err := st.Around(ctx, id, modelOnly.GetId(), 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(hidden.Messages); !slices.Equal(got, []int64{ask.GetId(), after.GetId()}) || hidden.Before != 1 || hidden.After != 1 {
		t.Errorf("window around model-only row = %v, want neighbors only", got)
	}
	all, err := placedIn(t, st, id)
	if err != nil {
		t.Fatal(err)
	}
	folded := shown(all, shownFold{})
	if got := rowIDList(placedMessages(folded)); !slices.Equal(got, []int64{ask.GetId(), live.GetId(), after.GetId()}) {
		t.Errorf("unfiltered fold shows %v", got)
	}
	// Latest row for this uid was rewound, so folds considering removed rows hide the message.
	if got := rowIDList(placedMessages(shown(all, shownFold{Removed: true}))); !slices.Equal(got, []int64{ask.GetId(), after.GetId()}) {
		t.Errorf("removed-aware fold shows %v", got)
	}
	// Once the active copy is also rewound, the folded call becomes visible.
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0 WHERE id = ?`, live.GetId())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := rowIDList(shownMessages(t, st, id)), []int64{ask.GetId(), call.GetId(), after.GetId()}; !slices.Equal(got, want) {
		t.Errorf("display shows %v, want folded call %v", got, want)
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

// Across a session lineage, shown folds rows by uid using minimum display slot, highest active flag and ID, and hides rewound messages.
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
		// Earlier session: folded a, model-only shortened b with archived twin, and folded c rewound in later session.
		row(1, 1, "a", "folded"),
		row(2, 2, "b", "model"), row(5, 2, "b", "folded"),
		row(3, 3, "c", "folded"),
		// Later session: active copy of a, copy of shortened b with twin body, rewound c, and new message d.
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
		t.Errorf("lineage shows rows/slots %v, want %v", got, want)
	}
	if got := rowIDList(placedMessages(shown(rows, shownFold{}))); !slices.Equal(got, []int64{10, 12, 3, 14}) {
		t.Errorf("unremoved-only lineage fold shows %v", got)
	}
}

// Mutations never alter existing display slots and preserve deduplicated display identity across pruning, compaction, branching, rewind, retract, maintenance, export/import, and deletion.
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
		t.Fatalf("appended messages show as %v, want %v", got, uids)
	}

	// Repeated pruning preserves the original body in user display.
	twin := pruneRow(t, st, t1.GetId(), "[output pruned]")
	again := pruneRow(t, st, t1.GetId(), "[output pruned again]")
	watch.look("Prune")
	for _, row := range []int64{twin, again} {
		if slot := displaySlot(t, st, row); !slot.Valid || slot.Int64 != t1.GetId() {
			t.Errorf("twin %d has slot %v, want pruned row %d", row, slot, t1.GetId())
		}
	}
	list := shownMessages(t, st, id)
	if got := messageUIDList(list); !slices.Equal(got, uids) {
		t.Errorf("pruned transcript shows %v, want %v", got, uids)
	}
	if body := messageWithUID(list, t1.GetUid()); body.GetId() != twin || body.GetText() != "long output one" || body.GetToolCallUid() != t1.GetToolCallUid() {
		t.Errorf("pruned result shows row %d (%q, call_uid=%q), want original body", body.GetId(), body.GetText(), body.GetToolCallUid())
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got := messageWithUID(model, t1.GetUid()); got.GetId() != t1.GetId() || got.GetText() != "[output pruned again]" {
		t.Errorf("model sees row %d (%q) for pruned result, want newest shortened text", got.GetId(), got.GetText())
	}
	window, err := st.Around(ctx, id, twin, 1, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowIDList(window.Messages); !slices.Equal(got, []int64{a1.GetId(), twin, a2.GetId()}) || window.Before != 1 || window.After != 1 {
		t.Errorf("window around original body = %v", got)
	}
	if calls, _, err := st.ToolCalls(ctx, []string{id}); err != nil || calls["terminal"] != 2 {
		t.Errorf("ToolCalls = %v (%v), want 2", calls, err)
	}

	// Compaction archives the first turn and moves the second after the summary while preserving UID, pairing, observed flag, and original slot.
	summary := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "summary of the first turn", Summary: true, ModelOnly: true}
	if err := st.Compact(ctx, id, a2.GetId(), revisionOf(t, st, id), []*sessionsv1.Message{summary}, nil, nil); err != nil {
		t.Fatal(err)
	}
	watch.look("Compact")
	list = shownMessages(t, st, id)
	if got := messageUIDList(list); !slices.Equal(got, uids) {
		t.Errorf("compacted transcript shows %v, want %v", got, uids)
	}
	if body := messageWithUID(list, t1.GetUid()); body.GetId() != twin {
		t.Errorf("after compaction pruned result shows row %d, want original body %d", body.GetId(), twin)
	}
	model, err = st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := messageUIDList(model), []string{summary.GetUid(), u2.GetUid(), a3.GetUid(), t3.GetUid(), a4.GetUid()}; !slices.Equal(got, want) {
		t.Fatalf("model messages after compaction = %v, want %v", got, want)
	}
	for i, original := range []*sessionsv1.Message{u2, a3, t3, a4} {
		moved := model[i+1]
		if slot := displaySlot(t, st, moved.GetId()); !slot.Valid || slot.Int64 != original.GetId() {
			t.Errorf("moved row %d has slot %v, want first row %d", moved.GetId(), slot, original.GetId())
		}
		if shown := messageWithUID(list, original.GetUid()); shown.GetId() != moved.GetId() {
			t.Errorf("display shows row %d for moved message, want active copy %d", shown.GetId(), moved.GetId())
		}
	}
	if moved := model[1]; !moved.GetObserved() {
		t.Error("moved user message lost observed flag")
	}
	if moved := model[3]; moved.GetToolCallUid() == "" || moved.GetToolCallUid() != model[2].GetToolCalls()[0].GetUid() ||
		moved.GetToolCallUid() != a3.GetToolCalls()[0].GetUid() {
		t.Errorf("moved result paired with %q, want moved call uid %q", moved.GetToolCallUid(), a3.GetToolCalls()[0].GetUid())
	}

	// Retract updates text across all copies without altering display slots.
	if _, err := st.Retract(ctx, id, "p-2", "second question, reworded", nil); err != nil {
		t.Fatal(err)
	}
	watch.look("Retract")
	if shown := messageWithUID(shownMessages(t, st, id), u2.GetUid()); shown.GetText() != "second question, reworded" {
		t.Errorf("retracted message shows %q", shown.GetText())
	}
	// Marker cleaning clears the folded call text without altering display slots.
	if err := st.Maintain(ctx, &sessionsv1.MaintainRequest{Task: sessionsv1.Task_TASK_BARE_MARKERS}, func(string, sessions.Tone) {}); err != nil {
		t.Fatal(err)
	}
	watch.look("Maintain")
	if shown := messageWithUID(shownMessages(t, st, id), a1.GetUid()); shown.GetText() != "" {
		t.Errorf("cleaned call shows %q", shown.GetText())
	}

	// Branching before the second call copies visible history and model context with new slots in the branch.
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
		t.Fatalf("branch shows %v, want %v", got, want)
	}
	pairedCall := messageWithUID(cloned, a1.GetUid()).GetToolCalls()[0].GetUid()
	if body := messageWithUID(cloned, t1.GetUid()); body.GetText() != "long output one" || body.GetToolCallUid() != pairedCall {
		t.Errorf("branch shows pruned result %q paired with %q", body.GetText(), body.GetToolCallUid())
	}
	if question := messageWithUID(cloned, u2.GetUid()); !question.GetObserved() || question.GetPlatformId() != "" {
		t.Errorf("branched question has observed=%v platform_id=%q, want observed=true platform_id=\"\"", question.GetObserved(), question.GetPlatformId())
	}
	clonedModel, err := st.Messages(ctx, clone.GetId(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := messageUIDList(clonedModel), []string{summary.GetUid(), u2.GetUid()}; !slices.Equal(got, want) {
		t.Errorf("branch model messages = %v, want %v", got, want)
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
			t.Errorf("branch row %d has slot %v, want first row %d for uid", row.Message.GetId(), slot, first[uid])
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
		t.Errorf("branch metadata = fork_after_row_id:%d project:%q billing:%q, want %d project-a mode-a", fork, project.String,
			billing.String, last)
	}

	// Rewinding the branch hides the question while preserving the archived turn and pruned body.
	if err := st.Own(ctx, clone.GetId()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Rewind(ctx, clone.GetId(), messageWithUID(cloned, u2.GetUid()).GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Rewind")
	if got, want := messageUIDList(shownMessages(t, st, clone.GetId())), uids[:4]; !slices.Equal(got, want) {
		t.Errorf("rewound branch shows %v, want %v", got, want)
	}

	// Export/import round-trips preserve visible messages, UIDs, tool call pairings, and observed flags.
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
		t.Fatalf("import stored %v: %v", imported.GetIds(), err)
	}
	before, after := shownMessages(t, st, id), shownMessages(t, other, id)
	if !slices.Equal(messageUIDList(after), messageUIDList(before)) {
		t.Fatalf("imported session shows %v, want %v", messageUIDList(after), messageUIDList(before))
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
			t.Errorf("imported message %s = %v, want %v", m.GetUid(), got, m)
		}
	}

	// Deleting the branch removes its rows without altering source display slots.
	if _, err := st.Delete(ctx, clone.GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Delete")
	if rows, err := placedIn(t, st, clone.GetId()); err != nil || len(rows) != 0 {
		t.Errorf("deleted branch retained %d rows (%v)", len(rows), err)
	}

	// Rewind checks display slots across archived rows so rewinding before a pruned message hides both its body and shortened rows.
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
		t.Errorf("rewind past pruned message shows %v, want %v", got, want)
	}
	if _, err := st.Rewind(ctx, pruned, ask.GetId()); err != nil {
		t.Fatal(err)
	}
	watch.look("Rewind")
	if got := shownMessages(t, st, pruned); len(got) != 0 {
		t.Errorf("rewind to first message still shows %v", rowIDList(got))
	}
	if rows, err := placedIn(t, st, pruned); err != nil || len(rows) != 6 || slices.ContainsFunc(rows, func(row placedRow) bool {
		return !row.Message.GetRemoved()
	}) {
		t.Errorf("rewound rows not all marked removed (%v)", err)
	}
}

// Continuations copy model-visible rows along with visible bodies for pruned rows so the continuation displays original tool outputs.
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
		t.Fatalf("continuation shows %v, want %v", got, want)
	}
	if body := messageWithUID(list, result.GetUid()); body.GetText() != "long output" || body.GetModelOnly() {
		t.Errorf("continuation shows pruned result %q (model_only=%v), want original body", body.GetText(), body.GetModelOnly())
	}
	childModel, err := st.Messages(ctx, child.GetId(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	if shortened := messageWithUID(childModel, result.GetUid()); shortened.GetText() != "[output pruned]" || !shortened.GetModelOnly() {
		t.Errorf("continuation model sees pruned result %q (model_only=%v), want shortened text", shortened.GetText(),
			shortened.GetModelOnly())
	}
}

// compactShortened performs in-place compaction copying model-visible rows as model-only with shortened tool arguments and results.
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

// displayToolTexts extracts tool result text strings in message order.
func displayToolTexts(list []*sessionsv1.Message) []string {
	var out []string
	for _, m := range list {
		if m.GetRole() == sessionsv1.Role_ROLE_TOOL {
			out = append(out, m.GetText())
		}
	}
	return out
}

// Compacting and re-pruning shortened tool payloads preserve single user display of the archived original call/result and full export.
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
					t.Errorf("after %s display shows tool result %d times, want 1", step, len(got))
				}
				var replies []string
				for _, m := range display {
					if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
						replies = append(replies, m.GetText())
					}
				}
				if !slices.Equal(replies, []string{"Earlier progress", "Later answer"}) {
					t.Errorf("after %s display shows replies %q", step, replies)
				}
				if calls := messageWithUID(display, call.GetUid()).GetToolCalls(); len(calls) != 1 || calls[0].GetArguments() != arguments {
					t.Errorf("after %s display shows calls %.80v, want original arguments", step, calls)
				}
				window, err := st.Around(ctx, id, result.GetId(), 5, 0, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got := displayToolTexts(window.Messages); !slices.Equal(got, []string{full}) {
					t.Errorf("after %s window around result shows %d results", step, len(got))
				}
			}
			check("the compaction")
			model, err := st.Messages(ctx, id, sessions.Model)
			if err != nil {
				t.Fatal(err)
			}
			if got := displayToolTexts(model); !slices.Equal(got, []string{short}) {
				t.Fatalf("model sees tool results %q, want shortened text once", got)
			}
			carried, calls := messageWithUID(model, result.GetUid()), messageWithUID(model, call.GetUid()).GetToolCalls()
			if carried.GetShown() != "1000 lines" || carried.GetToolCallUid() == "" || carried.GetToolCallUid() != result.GetToolCallUid() ||
				len(calls) != 1 || calls[0].GetUid() != carried.GetToolCallUid() {
				t.Errorf("carried result has shown=%q call_uid=%q, want %q", carried.GetShown(), carried.GetToolCallUid(),
					result.GetToolCallUid())
			}
			// Pruning the carried copy creates a model-only twin at the result slot without changing display.
			twin := pruneRow(t, st, carried.GetId(), "[pruned again]")
			if slot := displaySlot(t, st, twin); !slot.Valid || slot.Int64 != result.GetId() {
				t.Errorf("carried copy twin has slot %v, want %d", slot, result.GetId())
			}
			check("the prune")
			transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{id}}})
			if err != nil || len(transcripts) != 1 {
				t.Fatalf("export returned %d sessions: %v", len(transcripts), err)
			}
			if !slices.Contains(displayToolTexts(transcripts[0].GetMessages()), full) {
				t.Error("export dropped full tool result")
			}
		})
	}
}

// Shown counts each logical message once across compaction and returns 0 for missing sessions.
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
		t.Fatalf("dialogue Shown = %d, want %d", got, len(texts))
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
		t.Errorf("post-compaction display = %q (last row %d), want %q (carried copy %d)", got, display[5].GetId(), texts,
			last.GetId())
	}
	if n, err := st.Shown(ctx, "no-such-session"); err != nil || n != 0 {
		t.Errorf("missing session Shown = %d (%v)", n, err)
	}
}

// Tool-calling replies fold by UID across lineage even when arguments are reordered or shortened; calls without IDs remain distinct.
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
				t.Fatalf("lineage shows %q, want ask and reply once each", got)
			}
			for _, row := range folded {
				if !own[row.Message.GetId()] {
					t.Errorf("parent alone shows row %d (%s)", row.Message.GetId(), row.Message.GetUid())
				}
			}
			if calls := folded[1].Message.GetToolCalls(); len(calls) != 1 || calls[0].GetArguments() != arguments ||
				calls[0].GetUid() != reply.GetToolCalls()[0].GetUid() {
				t.Errorf("reply calls = %v, want arguments %s with original UID", calls, arguments)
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
		t.Errorf("two ID-less calls displayed as %v, want %v", got, rowIDList(replies))
	}
}

// Steer rows sharing prompt text/timestamp each get distinct message UIDs and slots that survive compaction.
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
			t.Errorf("row %d has slot %d, want NULL", m.GetId(), slot.Int64)
		}
	}
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, rowIDList(list)) {
		t.Errorf("prompt + steer rows displayed as %v, want %v", got, rowIDList(list))
	}
	compactShortened(t, st, id, "summary", "")
	if got := rowIDList(shownMessages(t, st, id)); !slices.Equal(got, rowIDList(list)) {
		t.Errorf("post-compaction prompt + steer rows = %v, want %v", got, rowIDList(list))
	}
}
