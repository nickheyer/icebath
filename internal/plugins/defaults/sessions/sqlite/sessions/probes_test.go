package sessions

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// probeAppend appends messages to the end of a session in tests.
func probeAppend(t *testing.T, st *store, id string, list ...*sessionsv1.Message) {
	t.Helper()
	if err := st.Append(t.Context(), id, list...); err != nil {
		t.Fatal(err)
	}
}

// todoTool is the tool name used in LatestResult tests.
const todoTool = "todo"

// maxResult exceeds the length of any test tool result.
const maxResult = 10_000

// todoCall builds an assistant message invoking todoTool with id.
func todoCall(id string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: id, Name: todoTool, Arguments: "{}"}}}
}

// todoResult builds a tool result message for todoTool with id and text.
func todoResult(id, text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: text, ToolCallId: id, ToolName: todoTool}
}

// todoValid validates a JSON todo result payload with a slice of todos and optional integer revision.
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

// latestTodo calls LatestResult for todoTool and fails the test on error.
func latestTodo(t *testing.T, st *store, id string, longest int) (string, bool) {
	t.Helper()
	text, found, err := st.LatestResult(t.Context(), id, todoTool, longest, todoValid)
	if err != nil {
		t.Fatal(err)
	}
	return text, found
}

// Verifies that LatestDialogue returns the newest non-blank active user or assistant message and skips tool, system, and whitespace rows.
func TestLatestDialogueSkipsRowsThatAreNoDialogue(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := ownedTestSession(t, st)
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "hello there"), plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "the real preview"),
		resultMessage("call-p-0", "tool output"), plainMessage(sessionsv1.Role_ROLE_SYSTEM, "system note"),
		plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "    "))
	if text, found, err := st.LatestDialogue(ctx, id); err != nil || !found || text != "the real preview" {
		t.Fatalf("LatestDialogue returned %q, %v, %v", text, found, err)
	}
	if text, found, err := st.LatestDialogue(ctx, "msg-nope"); err != nil || found || text != "" {
		t.Fatalf("missing session returned %q, %v, %v", text, found, err)
	}
	other := ownedTestSession(t, st)
	probeAppend(t, st, other, resultMessage("call-p-1", "tool only"), plainMessage(sessionsv1.Role_ROLE_USER, "   "))
	if text, found, err := st.LatestDialogue(ctx, other); err != nil || found || text != "" {
		t.Fatalf("session without dialogue returned %q, %v, %v", text, found, err)
	}
	// Preserve exact stored whitespace.
	spaced := ownedTestSession(t, st)
	probeAppend(t, st, spaced, plainMessage(sessionsv1.Role_ROLE_USER, "  first  question "), resultMessage("call-p-2", "tool output"))
	if text, found, err := st.LatestDialogue(ctx, spaced); err != nil || !found || text != "  first  question " {
		t.Fatalf("LatestDialogue with spaces returned %q, %v, %v", text, found, err)
	}
}

// Verifies that LatestDialogue ignores rewound messages.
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
		t.Fatalf("after rewind, LatestDialogue returned %q, %v, %v", text, found, err)
	}
}

// Verifies StorageState across active, rewound, archived, superseded, and deleted rows.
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
		t.Fatalf("active row returned %+v, %v", got, found)
	}
	if got, found := state(elsewhere.GetId()); !found || got.Session != other {
		t.Fatalf("row in other session returned %+v, %v", got, found)
	}
	if _, err := st.Rewind(ctx, id, turns[2].GetId()); err != nil {
		t.Fatal(err)
	}
	if got, found := state(turns[3].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowRewound}) {
		t.Fatalf("rewound row returned %+v, %v", got, found)
	}
	if err := st.Compact(ctx, id, math.MaxInt64, compressionRevision(t, st, id), []*sessionsv1.Message{compressionSummary("summary")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if got, found := state(turns[0].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowArchived}) {
		t.Fatalf("archived row returned %+v, %v", got, found)
	}
	// A twin with different content marks the rewound row superseded; identical content does not.
	storedIn(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1 rewritten", Uid: turns[3].GetUid()})
	storedIn(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q1", Uid: turns[2].GetUid()})
	if got, found := state(turns[3].GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowRewound, Superseded: true}) {
		t.Fatalf("superseded rewound row returned %+v, %v", got, found)
	}
	if got, found := state(turns[2].GetId()); !found || got.Superseded {
		t.Fatalf("rewound row with identical copy returned %+v, %v", got, found)
	}
	// A rewound original remains superseded even after its rewritten twin is archived.
	original := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "second body", ToolCallId: "call-gone", ToolName: "terminal", Uid: "u-gone",
		Removed: true}
	storedIn(t, st, id, original)
	folded := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "archived copy", ToolCallId: "call-gone", ToolName: "terminal", Uid: "u-gone",
		Compacted: true}
	storedIn(t, st, id, folded)
	if got, found := state(original.GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowRewound, Superseded: true}) {
		t.Fatalf("rewound original with archived twin returned %+v, %v", got, found)
	}
	if got, found := state(folded.GetId()); !found || got != (sessions.StorageState{Session: id, State: sessions.RowArchived}) {
		t.Fatalf("archived twin returned %+v, %v", got, found)
	}
	last := slices.MaxFunc(rowsAll(t, st, id), func(a, b *sessionsv1.Message) int { return int(a.GetId() - b.GetId()) }).GetId()
	for _, message := range []int64{last + 1000, 0, -1} {
		if got, found := state(message); found {
			t.Fatalf("missing ID %d returned %+v", message, got)
		}
	}
	// Destructive replace removes rows so their IDs are no longer found.
	if err := st.Replace(ctx, id, sessions.ReplaceAll, false, []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "fresh")}); err != nil {
		t.Fatal(err)
	}
	if got, found := state(turns[0].GetId()); found {
		t.Fatalf("deleted row returned %+v", got)
	}
}

// Verifies Accepted and AcceptedRow across active, compacted, observed, assistant, and rewound rows.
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
		t.Fatalf("accepted returned %v, %d, want true, %d", held, row, first.GetId())
	}
	if held, row := accepted(id, "input-b"); held || row != 0 {
		t.Fatalf("absent admission returned %v, %d", held, row)
	}
	probeAppend(t, st, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "b", Admission: "input-b", Observed: true},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "c", Admission: "input-c"})
	if held, row := accepted(id, "input-b"); held || row != 0 {
		t.Fatalf("observed row returned %v, %d", held, row)
	}
	if held, row := accepted(id, "input-c"); held || row != 0 {
		t.Fatalf("assistant row returned %v, %d", held, row)
	}
	if held, row := accepted(ownedTestSession(t, st), "input-a"); held || row != 0 {
		t.Fatalf("unrelated session returned %v, %d", held, row)
	}
	if err := st.Compact(ctx, id, math.MaxInt64, compressionRevision(t, st, id), []*sessionsv1.Message{compressionSummary("S")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if held, row := accepted(id, "input-a"); !held || row != 0 {
		t.Fatalf("compacted row returned %v, %d, want true, 0", held, row)
	}
	rewound := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "d", Admission: "input-d"}
	probeAppend(t, st, id, rewound)
	if held, row := accepted(id, "input-d"); !held || row != rewound.GetId() {
		t.Fatalf("new row returned %v, %d", held, row)
	}
	if _, err := st.Rewind(ctx, id, rewound.GetId()); err != nil {
		t.Fatal(err)
	}
	if held, row := accepted(id, "input-d"); held || row != 0 {
		t.Fatalf("rewound row returned %v, %d", held, row)
	}
	if held, row := accepted("", "input-a"); held || row != 0 {
		t.Fatalf("empty session returned %v, %d", held, row)
	}
	if held, row := accepted(id, ""); held || row != 0 {
		t.Fatalf("empty admission returned %v, %d", held, row)
	}
}

// Verifies Nearby window bounds, side counts, cross-session isolation, and negative window behavior.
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
		t.Fatalf("window around m4 = %v, before=%d, after=%d", rowIDList(got.Messages), got.Before, got.After)
	}
	if got := near(id, ids[0], 3); got.Before != 0 || got.After != 3 {
		t.Fatalf("window around m0 has before=%d, after=%d", got.Before, got.After)
	}
	if got := near(id, ids[9], 3); !slices.Equal(rowIDList(got.Messages), ids[6:]) || got.After != 0 {
		t.Fatalf("window around rewound m9 = %v, after=%d", rowIDList(got.Messages), got.After)
	}
	if got := near(ownedTestSession(t, st), ids[4], 5); got.Messages != nil || got.Before != 0 || got.After != 0 {
		t.Fatalf("unrelated session returned %+v", got)
	}
	if got := near(id, ids[4], -3); !slices.Equal(rowIDList(got.Messages), ids[4:5]) || got.Before != 0 || got.After != 0 {
		t.Fatalf("negative window returned %v", rowIDList(got.Messages))
	}
}

// Verifies LatestResult lineage traversal, call pairing, length limits, and validation predicates.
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
		t.Fatalf("continuation returned %q, %v", text, found)
	}
	if text, found := latestTodo(t, st, "absent", maxResult); found {
		t.Fatalf("missing session returned %q", text)
	}
	probeAppend(t, st, child, todoCall("clear"), todoResult("clear", empty))
	if text, found := latestTodo(t, st, child, maxResult); !found || text != empty {
		t.Fatalf("after clear, continuation returned %q, %v", text, found)
	}
	// Unpaired tool result after a user message is ignored.
	probeAppend(t, st, child, plainMessage(sessionsv1.Role_ROLE_USER, "unrelated"), todoResult("plan", state))
	if text, found := latestTodo(t, st, child, maxResult); !found || text != empty {
		t.Fatalf("unpaired result returned %q, %v", text, found)
	}
	branch := madeFrom(t, st, parent, sessions.RelationBranch)
	if err := st.Own(ctx, branch); err != nil {
		t.Fatal(err)
	}
	if text, found := latestTodo(t, st, branch, maxResult); found {
		t.Fatalf("branch returned parent result %q", text)
	}
	probeAppend(t, st, branch, todoCall("branch-plan"), todoResult("branch-plan", state), todoCall("invalid"), todoResult("invalid", invalid))
	if text, found := latestTodo(t, st, branch, maxResult); !found || text != state {
		t.Fatalf("branch returned %q, %v", text, found)
	}
	if text, found := latestTodo(t, st, branch, len(state)); !found || text != state {
		t.Fatalf("exact-length result returned %q, %v", text, found)
	}
	if text, found := latestTodo(t, st, branch, len(state)-1); found {
		t.Fatalf("oversized result returned %q", text)
	}
	// With nil validator, the newest paired result is returned; unmatched tools return false.
	if text, found, err := st.LatestResult(ctx, branch, todoTool, maxResult, nil); err != nil || !found || text != invalid {
		t.Fatalf("LatestResult with nil validator returned %q, %v, %v", text, found, err)
	}
	if text, found, err := st.LatestResult(ctx, branch, "other", maxResult, nil); err != nil || found {
		t.Fatalf("other tool returned %q, %v", text, err)
	}
	if text, found, err := st.LatestResult(ctx, branch, "", maxResult, nil); err != nil || found {
		t.Fatalf("empty tool returned %q, %v", text, err)
	}
}

// Verifies that deactivating a carried-forward tool result suppresses older copies in the child while leaving the parent intact.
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
		t.Fatalf("continuation returned %q, %v", text, found)
	}
	for _, m := range copies {
		if done, err := st.Deactivate(ctx, child, m.GetId()); err != nil || !done {
			t.Fatalf("Deactivate(%d) returned %v, %v", m.GetId(), done, err)
		}
	}
	if text, found := latestTodo(t, st, child, maxResult); found {
		t.Fatalf("deactivated result remained visible: %q", text)
	}
	if text, found := latestTodo(t, st, parent, maxResult); !found || text != state {
		t.Fatalf("parent session returned %q, %v", text, found)
	}
}

// Verifies that LatestResult orders results by display_slot so newer results outrank archived twins created later.
func TestLatestResultReadsByPlace(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	older := `{"todos":[{"id":"1","content":"old","status":"pending"}],"revision":1}`
	newer := `{"todos":[{"id":"1","content":"new","status":"pending"}],"revision":2}`
	id := ownedTestSession(t, st)
	pruned, kept := todoResult("first", older), todoResult("second", newer)
	probeAppend(t, st, id, todoCall("first"), pruned, plainMessage(sessionsv1.Role_ROLE_USER, "next"), todoCall("second"), kept)
	// Archive the original result at its display_slot and replace the live row with a model-only placeholder.
	rowsExec(t, st, `INSERT INTO messages (session_id, role, content, tool_call_id, tool_name, timestamp, active, compacted, model_only, message_uid,
		display_slot) SELECT session_id, role, content, tool_call_id, tool_name, timestamp, 0, 1, 0, message_uid, COALESCE(display_slot, id)
		FROM messages WHERE id = ?`, pruned.GetId())
	rowsExec(t, st, `UPDATE messages SET content = '[pruned]', model_only = 1 WHERE id = ?`, pruned.GetId())
	if text, found := latestTodo(t, st, id, maxResult); !found || text != newer {
		t.Fatalf("newer result was outranked: %q, %v", text, found)
	}
	if done, err := st.Deactivate(ctx, id, kept.GetId()); err != nil || !done {
		t.Fatalf("Deactivate returned %v, %v", done, err)
	}
	if text, found := latestTodo(t, st, id, maxResult); !found || text != older {
		t.Fatalf("archived twin returned %q, %v", text, found)
	}
}

// Verifies HasMessages returns true only after at least one message row is stored.
func TestHasMessagesReadsTheWholeStore(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	if held, err := st.HasMessages(ctx); err != nil || held {
		t.Fatalf("empty store returned %v, %v", held, err)
	}
	id := ownedTestSession(t, st)
	if held, err := st.HasMessages(ctx); err != nil || held {
		t.Fatalf("store with empty session returned %v, %v", held, err)
	}
	probeAppend(t, st, id, plainMessage(sessionsv1.Role_ROLE_USER, "hello"))
	if held, err := st.HasMessages(ctx); err != nil || !held {
		t.Fatalf("store with message returned %v, %v", held, err)
	}
}
