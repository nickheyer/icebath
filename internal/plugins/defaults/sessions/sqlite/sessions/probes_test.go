package sessions

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// probeAppend stores the messages at the end of the session, which gives each its id
func probeAppend(t *testing.T, st *store, id string, list ...*sessionsv1.Message) {
	t.Helper()
	if err := st.Append(t.Context(), id, list...); err != nil {
		t.Fatal(err)
	}
}

// Name of the tool whose results the tests of LatestResult read
const todoTool = "todo"

// Longest result the tests of LatestResult read, longer than any they store
const maxResult = 10_000

// todoCall is an assistant reply that calls the tool under the id
func todoCall(id string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: todoTool, Arguments: "{}"}}}
}

// todoResult is a result of the tool for the call under the id
func todoResult(id, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: text, ToolCallId: id, ToolName: todoTool}
}

// todoValid accepts a result the way the todo tool reads one: a JSON object whose todos is a list and whose revision, when set, is a whole
// number
func todoValid(text string) bool {
	var held struct {
		Todos    []any           `json:"todos"`
		Revision json.RawMessage `json:"revision"`
	}
	if json.Unmarshal([]byte(text), &held) != nil || held.Todos == nil {
		return false
	}
	var n int
	return len(held.Revision) == 0 || json.Unmarshal(held.Revision, &n) == nil
}

// latestTodo reads the newest valid todo result of the session at most longest characters long, and fails the test on an error
func latestTodo(t *testing.T, st *store, id string, longest int) (string, bool) {
	t.Helper()
	text, found, err := st.LatestResult(t.Context(), id, todoTool, longest, todoValid)
	if err != nil {
		t.Fatal(err)
	}
	return text, found
}

// The newest active user or assistant row whose text is not blank answers, not merely the newest row: tool results, system notes and a
// reply of spaces are passed over (upstream test_latest_dialogue_message_skips_non_dialogue_and_blank_rows, ..._typed_none_arms)
func TestLatestDialogueSkipsRowsThatAreNoDialogue(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "hello there"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "the real preview"),
		resultMessage("call-p-0", "tool output"), plainMessage(sessionsv1.Role_ROLE_SYSTEM, "system note"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "    "))
	if text, found, err := st.LatestDialogue(ctx, id); err != nil || !found || text != "the real preview" {
		t.Fatalf("the latest dialogue is %q, %v, %v", text, found, err)
	}
	if text, found, err := st.LatestDialogue(ctx, "msg-nope"); err != nil || found || text != "" {
		t.Fatalf("a session the store does not have answered %q, %v, %v", text, found, err)
	}
	other := ownedTestSession(t, st)
	probeAppend(t, st, other, resultMessage("call-p-1", "tool only"), plainMessage(sessionsv1.Role_ROLE_USER, "   "))
	if text, found, err := st.LatestDialogue(ctx, other); err != nil || found || text != "" {
		t.Fatalf("a session without dialogue answered %q, %v, %v", text, found, err)
	}
	// The text is the stored cell as it is, spaces kept (upstream test_latest_dialogue_message_is_the_stored_content_cell)
	spaced := ownedTestSession(t, st)
	probeAppend(t, st, spaced, plainMessage(sessionsv1.Role_ROLE_USER, "  first  question "), resultMessage("call-p-2", "tool output"))
	if text, found, err := st.LatestDialogue(ctx, spaced); err != nil || !found || text != "  first  question " {
		t.Fatalf("the latest dialogue with spaces is %q, %v, %v", text, found, err)
	}
}

// A rewound row never answers, though it is newer (upstream test_latest_dialogue_message_ignores_rewound_history)
func TestLatestDialogueLeavesRewoundRowsOut(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	turns := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "user turn 0"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "assistant turn 0"),
		plainMessage(sessionsv1.Role_ROLE_USER, "user turn 1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "assistant turn 1")}
	probeAppend(t, st, id, turns...)
	if _, err := st.Rewind(ctx, id, turns[2].GetId()); err != nil {
		t.Fatal(err)
	}
	if text, found, err := st.LatestDialogue(ctx, id); err != nil || !found || text != "assistant turn 0" {
		t.Fatalf("after the rewind the latest dialogue is %q, %v, %v", text, found, err)
	}
}

// A row's id alone names its session and state, for rows of every state. A rewound row is superseded only while a copy of its message
// with other text is active or folded. An id no row has, and 0, find nothing (upstream test_message_storage_state_*)
func TestStorageStateNamesTheSessionAndStateOfAnyRow(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	state := func(message int64) (sessions.StorageState, bool) {
		t.Helper()
		got, found, err := st.StorageState(ctx, message)
		if err != nil {
			t.Fatal(err)
		}
		return got, found
	}
	id := ownedTestSession(t, st)
	turns := []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "q0"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a0"),
		plainMessage(sessionsv1.Role_ROLE_USER, "q1"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "a1")}
	probeAppend(t, st, id, turns...)
	other := ownedTestSession(t, st)
	elsewhere := plainMessage(sessionsv1.Role_ROLE_USER, "elsewhere")
	probeAppend(t, st, other, elsewhere)
	if got, found := state(turns[0].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowActive}) {
		t.Fatalf("an active row reads %+v, %v", got, found)
	}
	if got, found := state(elsewhere.GetId()); !found || got.Session != other {
		t.Fatalf("a row of another session reads %+v, %v", got, found)
	}
	if _, err := st.Rewind(ctx, id, turns[2].GetId()); err != nil {
		t.Fatal(err)
	}
	if got, found := state(turns[3].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowRewound}) {
		t.Fatalf("a rewound row reads %+v, %v", got, found)
	}
	if err := st.Compact(ctx, id, math.MaxInt64, compressionRevision(t, st, id), []*sessionsv1.Message{compressionSummary("summary")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, found := state(turns[0].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowArchived}) {
		t.Fatalf("a folded row reads %+v, %v", got, found)
	}
	// A copy of a1 with other text makes the rewound a1 superseded, and a copy of q1 with the same text leaves q1 as it was
	storedIn(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1 rewritten", Uid: turns[3].GetUid()})
	storedIn(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q1", Uid: turns[2].GetUid()})
	if got, found := state(turns[3].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowRewound, Superseded: true}) {
		t.Fatalf("a rewound row with a rewritten copy reads %+v, %v", got, found)
	}
	if got, found := state(turns[2].GetId()); !found || got.Superseded {
		t.Fatalf("a rewound row with a copy of the same text reads %+v, %v", got, found)
	}
	// A rewound original stays superseded once its rewritten copy is itself folded, and the folded copy is not superseded (upstream
	// test_search_contract.py:256, message_storage_state marks exactly the superseded originals)
	original := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "second body", ToolCallId: "call-gone", ToolName: "terminal", Uid: "u-gone",
		Removed: true}
	storedIn(t, st, id, original)
	folded := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "archived copy", ToolCallId: "call-gone", ToolName: "terminal", Uid: "u-gone",
		Compacted: true}
	storedIn(t, st, id, folded)
	if got, found := state(original.GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowRewound, Superseded: true}) {
		t.Fatalf("a rewound original whose rewritten copy is folded reads %+v, %v", got, found)
	}
	if got, found := state(folded.GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowArchived}) {
		t.Fatalf("the folded copy reads %+v, %v", got, found)
	}
	last := slices.MaxFunc(rowsAll(t, st, id), func(a, b *sessionsv1.Message) int { return int(a.GetId() - b.GetId()) }).GetId()
	for _, message := range []int64{last + 1000, 0, -1} {
		if got, found := state(message); found {
			t.Fatalf("the id %d reads %+v", message, got)
		}
	}
	// A destructive replace takes the rows, and their ids stop naming one
	if err := st.Replace(ctx, id, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "fresh")}); err != nil {
		t.Fatal(err)
	}
	if got, found := state(turns[0].GetId()); found {
		t.Fatalf("a row a replace deleted reads %+v", got)
	}
}

// A user row that no one marked seen and that the turn of the input appended answers for the input while it is active or folded, never
// once rewound, and the row a turn answers is the newest active one (upstream test_has_gateway_input_owner_predicate,
// test_gateway_input_owner_row_is_the_newest_active_marked_user_row)
func TestAcceptedFindsTheUserRowOfAnInput(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	accepted := func(id, admission string) (bool, int64) {
		t.Helper()
		held, err := st.Accepted(ctx, id, admission)
		if err != nil {
			t.Fatal(err)
		}
		row, err := st.AcceptedRow(ctx, id, admission)
		if err != nil {
			t.Fatal(err)
		}
		return held, row
	}
	id := ownedTestSession(t, st)
	first := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "a", Admission: "input-a"}
	probeAppend(t, st, id, first)
	if held, row := accepted(id, "input-a"); !held || row != first.GetId() {
		t.Fatalf("the input's row reads %v, %d, want true, %d", held, row, first.GetId())
	}
	if held, row := accepted(id, "input-b"); held || row != 0 {
		t.Fatalf("an input with no row reads %v, %d", held, row)
	}
	probeAppend(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "b", Admission: "input-b", Observed: true},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "c", Admission: "input-c"})
	if held, row := accepted(id, "input-b"); held || row != 0 {
		t.Fatalf("a row marked seen reads %v, %d", held, row)
	}
	if held, row := accepted(id, "input-c"); held || row != 0 {
		t.Fatalf("an assistant row reads %v, %d", held, row)
	}
	if held, row := accepted(ownedTestSession(t, st), "input-a"); held || row != 0 {
		t.Fatalf("another session reads %v, %d", held, row)
	}
	if err := st.Compact(ctx, id, math.MaxInt64, compressionRevision(t, st, id), []*sessionsv1.Message{compressionSummary("S")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if held, row := accepted(id, "input-a"); !held || row != 0 {
		t.Fatalf("a folded row reads %v, %d, want true, 0", held, row)
	}
	rewound := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "d", Admission: "input-d"}
	probeAppend(t, st, id, rewound)
	if held, row := accepted(id, "input-d"); !held || row != rewound.GetId() {
		t.Fatalf("a new row reads %v, %d", held, row)
	}
	if _, err := st.Rewind(ctx, id, rewound.GetId()); err != nil {
		t.Fatal(err)
	}
	if held, row := accepted(id, "input-d"); held || row != 0 {
		t.Fatalf("a rewound row reads %v, %d", held, row)
	}
	if held, row := accepted("", "input-a"); held || row != 0 {
		t.Fatalf("an empty session reads %v, %d", held, row)
	}
	if held, row := accepted(id, ""); held || row != 0 {
		t.Fatalf("an empty input reads %v, %d", held, row)
	}
}

// The window holds up to window rows on each side of the message in id order, over rows of every state, and counts the rows on each side.
// A message of another session reads an empty window, and a negative window holds the message alone (upstream
// test_read_around_window_counts_and_foreign_anchor)
func TestNearbyReadsRowsOfEveryState(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	var list []*sessionsv1.Message
	for i := range 10 {
		role := sessionsv1.Role_ROLE_USER
		if i%2 == 1 {
			role = sessionsv1.Role_ROLE_ASSISTANT
		}
		list = append(list, plainMessage(role, fmt.Sprintf("m%d", i)))
	}
	probeAppend(t, st, id, list...)
	if _, err := st.Rewind(ctx, id, list[8].GetId()); err != nil {
		t.Fatal(err)
	}
	ids := rowIDList(list)
	near := func(session string, message int64, window int) sessions.Window {
		t.Helper()
		got, err := st.Nearby(ctx, session, message, window)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := near(id, ids[4], 2); !slices.Equal(rowIDList(got.Messages), ids[2:7]) || got.Before != 2 || got.After != 2 {
		t.Fatalf("the window around m4 is %v, %d before and %d after", rowIDList(got.Messages), got.Before, got.After)
	}
	if got := near(id, ids[0], 3); got.Before != 0 || got.After != 3 {
		t.Fatalf("the window around m0 counts %d before and %d after", got.Before, got.After)
	}
	if got := near(id, ids[9], 3); !slices.Equal(rowIDList(got.Messages), ids[6:]) || got.After != 0 {
		t.Fatalf("the window around the rewound m9 is %v, %d after", rowIDList(got.Messages), got.After)
	}
	if got := near(ownedTestSession(t, st), ids[4], 5); got.Messages != nil || got.Before != 0 || got.After != 0 {
		t.Fatalf("a message of another session reads %+v", got)
	}
	if got := near(id, ids[4], -3); !slices.Equal(rowIDList(got.Messages), ids[4:5]) || got.Before != 0 || got.After != 0 {
		t.Fatalf("a negative window reads %v", rowIDList(got.Messages))
	}
}

// The newest valid result of the tool counts, from the session and then from the sessions it continues, while a call of the tool under its
// call id is the reply before it. A branch reads alone, an invalid result and one longer than the limit are passed over, and a session the
// store does not have finds nothing (upstream test_latest_todo_result_preserves_lineage_and_pairing)
func TestLatestResultFollowsTheLineageAndThePairing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	state := `{"todos":[{"id":"a","content":"plan","status":"pending"}],"revision":1}`
	empty := `{"todos":[],"revision":2}`
	invalid := `{"todos":[],"revision":"invalid"}`
	parent := ownedTestSession(t, st)
	probeAppend(t, st, parent, plainMessage(sessionsv1.Role_ROLE_USER, "plan it"), todoCall("plan"), todoResult("plan", state))
	child := continuedFrom(t, st, parent)
	if text, found := latestTodo(t, st, child, maxResult); !found || text != state {
		t.Fatalf("the continuation reads %q, %v", text, found)
	}
	if text, found := latestTodo(t, st, "absent", maxResult); found {
		t.Fatalf("a session the store does not have reads %q", text)
	}
	probeAppend(t, st, child, todoCall("clear"), todoResult("clear", empty))
	if text, found := latestTodo(t, st, child, maxResult); !found || text != empty {
		t.Fatalf("after a clear the continuation reads %q, %v", text, found)
	}
	// A result whose reply before it is a user row pairs with no call, so the cleared list stands
	probeAppend(t, st, child, plainMessage(sessionsv1.Role_ROLE_USER, "unrelated"), todoResult("plan", state))
	if text, found := latestTodo(t, st, child, maxResult); !found || text != empty {
		t.Fatalf("an unpaired result is read: %q, %v", text, found)
	}
	branch := madeFrom(t, st, parent, sessions.RelationBranch)
	if err := st.Own(ctx, branch); err != nil {
		t.Fatal(err)
	}
	if text, found := latestTodo(t, st, branch, maxResult); found {
		t.Fatalf("a branch reads its parent's result %q", text)
	}
	probeAppend(t, st, branch, todoCall("branch-plan"), todoResult("branch-plan", state), todoCall("invalid"), todoResult("invalid", invalid))
	if text, found := latestTodo(t, st, branch, maxResult); !found || text != state {
		t.Fatalf("the branch reads %q, %v", text, found)
	}
	if text, found := latestTodo(t, st, branch, len(state)); !found || text != state {
		t.Fatalf("a result as long as the limit reads %q, %v", text, found)
	}
	if text, found := latestTodo(t, st, branch, len(state)-1); found {
		t.Fatalf("a result longer than the limit is read: %q", text)
	}
	// Without a check the newest paired result counts, and a call of another tool or a result of another tool never does
	if text, found, err := st.LatestResult(ctx, branch, todoTool, maxResult, nil); err != nil || !found || text != invalid {
		t.Fatalf("without a check the branch reads %q, %v, %v", text, found, err)
	}
	if text, found, err := st.LatestResult(ctx, branch, "other", maxResult, nil); err != nil || found {
		t.Fatalf("another tool reads %q, %v", text, err)
	}
	if text, found, err := st.LatestResult(ctx, branch, "", maxResult, nil); err != nil || found {
		t.Fatalf("an empty tool reads %q, %v", text, err)
	}
}

// A continuation that copied the turn and then took its copy back reads no list, as the display read hides the message, while the session
// it continues still reads its own copy (upstream test_a_plan_whose_newer_copy_was_removed_is_not_restored_from_an_older_copy)
func TestLatestResultSkipsAListWhoseNewerCopyWasTakenBack(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	state := `{"todos":[{"id":"1","content":"ship it","status":"pending"}],"revision":1}`
	turn := func() []*sessionsv1.Message {
		call := todoCall("call-todo")
		call.Uid = "todo-uid-assistant"
		result := todoResult("call-todo", state)
		result.Uid = "todo-uid-tool"
		return []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "plan it", Uid: "todo-uid-user"}, call, result}
	}
	parent := ownedTestSession(t, st)
	probeAppend(t, st, parent, turn()...)
	copies := turn()
	child := continuedFrom(t, st, parent, append([]*sessionsv1.Message{compressionSummary("so far")}, copies...)...)
	if text, found := latestTodo(t, st, child, maxResult); !found || text != state {
		t.Fatalf("the continuation reads %q, %v", text, found)
	}
	for _, m := range copies {
		if done, err := st.Deactivate(ctx, child, m.GetId()); err != nil || !done {
			t.Fatalf("taking back the copy %d answered %v, %v", m.GetId(), done, err)
		}
	}
	if text, found := latestTodo(t, st, child, maxResult); found {
		t.Fatalf("a list whose copy was taken back is read: %q", text)
	}
	if text, found := latestTodo(t, st, parent, maxResult); !found || text != state {
		t.Fatalf("the session continued reads %q, %v", text, found)
	}
}

// Results are read in the order a user reads them, by place: the archived twin of a pruned result keeps the place of its message, so a
// newer result outranks it though the twin has a greater id, and the twin pairs with the call at its place
func TestLatestResultReadsByPlace(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	older := `{"todos":[{"id":"1","content":"old","status":"pending"}],"revision":1}`
	newer := `{"todos":[{"id":"1","content":"new","status":"pending"}],"revision":2}`
	id := ownedTestSession(t, st)
	pruned, kept := todoResult("first", older), todoResult("second", newer)
	probeAppend(t, st, id, todoCall("first"), pruned, plainMessage(sessionsv1.Role_ROLE_USER, "next"), todoCall("second"), kept)
	// The prune of the first result: an archived twin with its body at its place, and the live row a short note only the model reads
	rowsExec(t, st, `INSERT INTO messages (session_id, role, content, tool_call_id, tool_name, timestamp, active, compacted, model_only, message_uid,
		display_slot) SELECT session_id, role, content, tool_call_id, tool_name, timestamp, 0, 1, 0, message_uid, COALESCE(display_slot, id)
		FROM messages WHERE id = ?`, pruned.GetId())
	rowsExec(t, st, `UPDATE messages SET content = '[pruned]', model_only = 1 WHERE id = ?`, pruned.GetId())
	if text, found := latestTodo(t, st, id, maxResult); !found || text != newer {
		t.Fatalf("the newer result is outranked: %q, %v", text, found)
	}
	if done, err := st.Deactivate(ctx, id, kept.GetId()); err != nil || !done {
		t.Fatalf("taking back the newer result answered %v, %v", done, err)
	}
	if text, found := latestTodo(t, st, id, maxResult); !found || text != older {
		t.Fatalf("the twin at its place reads %q, %v", text, found)
	}
}

// HasMessages is false for a store without transcript rows, sessions or not, and true once one row is stored (upstream
// test_has_any_message_and_spillover_reference_rows_read_the_whole_scope)
func TestHasMessagesReadsTheWholeStore(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	if held, err := st.HasMessages(ctx); err != nil || held {
		t.Fatalf("a new store has messages: %v, %v", held, err)
	}
	id := ownedTestSession(t, st)
	if held, err := st.HasMessages(ctx); err != nil || held {
		t.Fatalf("a store with an empty session has messages: %v, %v", held, err)
	}
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "hello"))
	if held, err := st.HasMessages(ctx); err != nil || !held {
		t.Fatalf("a store with a message has none: %v, %v", held, err)
	}
}
