package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// pruneOwned opens a store with a session this process runs, holding the messages, and returns the store and the session
func pruneOwned(t *testing.T, messages ...*sessionsv1.Message) (*store, string) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Own(ctx, created.GetId()); err != nil {
		t.Fatal(err)
	}
	if len(messages) > 0 {
		if err := st.Append(ctx, created.GetId(), messages...); err != nil {
			t.Fatal(err)
		}
	}
	return st, created.GetId()
}

// pruneTurnMessages returns a tool turn: the prompt, a reply that calls a tool and the tool's long result
func pruneTurnMessages() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "run it"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: "{}"}}},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "call-1", ToolName: "terminal"},
	}
}

// pruneTurn opens a store with a session this process runs that holds a tool turn, and returns the store, the session and the turn as the
// model reads it
func pruneTurn(t *testing.T) (*store, string, []*sessionsv1.Message) {
	t.Helper()
	st, id := pruneOwned(t, pruneTurnMessages()...)
	return st, id, pruneRows(t, st, id, sessions.Model)
}

// pruneRows reads the messages of the session that the view reads
func pruneRows(t *testing.T, st *store, id string, view sessions.View) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Messages(t.Context(), id, view)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// prunedCopy returns a copy of the message with the text, the way a prune cuts a message down
func prunedCopy(m *sessionsv1.Message, text string) *sessionsv1.Message {
	out := proto.Clone(m).(*sessionsv1.Message)
	out.Text = text
	return out
}

// pruneExec runs one statement in a write of the store
func pruneExec(t *testing.T, st *store, statement string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// pruneScan reads one row of a query into dest
func pruneScan(t *testing.T, st *store, query string, args []any, dest ...any) {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if err := db.QueryRowContext(t.Context(), query, args...).Scan(dest...); err != nil {
		t.Fatal(err)
	}
}

func prunedTexts(list []*sessionsv1.Message) []string {
	out := make([]string, len(list))
	for i, m := range list {
		out[i] = m.GetText()
	}
	return out
}

func prunedIDs(list []*sessionsv1.Message) []int64 {
	out := make([]int64, len(list))
	for i, m := range list {
		out[i] = m.GetId()
	}
	return out
}

// pruneTwins returns the rows of the list a compaction or a prune archived, in id order
func pruneTwins(list []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range list {
		if m.GetCompacted() {
			out = append(out, m)
		}
	}
	return out
}

// callUIDList returns the uid of each call
func callUIDList(calls []*sessionsv1.ToolCall) []string {
	out := make([]string, len(calls))
	for i, call := range calls {
		out[i] = call.GetUid()
	}
	return out
}

// A prune rewrites the row it changed in place: the row keeps its id and its place for the model, takes the new text and becomes
// model-only, and one archived twin keeps its old body at its display slot, which the user is shown in the message's place. A change
// without a difference writes nothing and stamps nothing, the patch lands in the model settings, the counts stay and the revision moves
// (upstream test_rewrite_pruned_rows_rewrites_in_place_and_keeps_the_old_body_archived)
func TestRewritePrunedRewritesInPlace(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	call, result := turn[1], turn[2]
	shortened := prunedCopy(result, "[pruned]")
	kept := proto.Clone(call).(*sessionsv1.Message)
	_, _, revision, err := st.TranscriptMark(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: shortened},
		{Original: call, Before: call, Replacement: kept}}, map[string]any{"_prune_anchor": 3})
	if err != nil || n != 1 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	if shortened.GetVersion() == "" || shortened.GetVersion() == result.GetVersion() {
		t.Errorf("the replacement carries the version %q, the row had %q", shortened.GetVersion(), result.GetVersion())
	}
	if kept.GetVersion() != call.GetVersion() {
		t.Error("a change without a difference stamped its replacement")
	}

	model := pruneRows(t, st, id, sessions.Model)
	if !slices.Equal(prunedIDs(model), prunedIDs(turn)) || !slices.Equal(prunedTexts(model), []string{"run it", "", "[pruned]"}) {
		t.Fatalf("the model reads %v %q", prunedIDs(model), prunedTexts(model))
	}
	if !model[2].GetModelOnly() || model[1].GetModelOnly() || model[2].GetVersion() != shortened.GetVersion() {
		t.Errorf("the rewritten row reads model only %v and version %q, the replacement has %q", model[2].GetModelOnly(), model[2].GetVersion(),
			shortened.GetVersion())
	}
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 1 {
		t.Fatalf("the prune archived %d rows", len(twins))
	}
	twin := twins[0]
	if twin.GetText() != "long output" || twin.GetModelOnly() || twin.GetUid() != result.GetUid() || twin.GetVersion() != result.GetVersion() {
		t.Errorf("the twin reads %q, model only %v, uid %q, version %q", twin.GetText(), twin.GetModelOnly(), twin.GetUid(), twin.GetVersion())
	}
	var twinSlot, liveSlot sql.NullInt64
	pruneScan(t, st, `SELECT (SELECT display_slot FROM messages WHERE id = ?), (SELECT display_slot FROM messages WHERE id = ?)`,
		[]any{twin.GetId(), result.GetId()}, &twinSlot, &liveSlot)
	if !twinSlot.Valid || twinSlot.Int64 != result.GetId() || liveSlot.Valid {
		t.Errorf("the twin is at the slot %v and the row at %v, want %d and none", twinSlot, liveSlot, result.GetId())
	}

	display := pruneRows(t, st, id, sessions.Display)
	if !slices.Equal(prunedTexts(display), []string{"run it", "", "long output"}) || display[2].GetId() != twin.GetId() {
		t.Errorf("the user is shown %q (rows %v)", prunedTexts(display), prunedIDs(display))
	}
	if shown, err := st.Shown(ctx, id); err != nil || shown != 3 {
		t.Errorf("Shown counts %d (%v)", shown, err)
	}
	session, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(session.GetModelConfig()), &config); err != nil || config["_prune_anchor"] != float64(3) {
		t.Errorf("the model settings read %s (%v)", session.GetModelConfig(), err)
	}
	var messages, calls, moved int64
	pruneScan(t, st, `SELECT message_count, tool_call_count, transcript_revision FROM sessions WHERE id = ?`, []any{id}, &messages, &calls, &moved)
	if messages != 3 || calls != 1 {
		t.Errorf("the session counts %d messages and %d tool calls", messages, calls)
	}
	if moved == revision {
		t.Error("the prune left the transcript revision where it was")
	}
}

// A second prune of a row reads the row again and leaves a twin that only the model ever read, so the user is still shown the original
// body once. A prune that holds the version of the row before the first prune refuses as stale
func TestRewritePrunedTwiceShowsTheOriginalOnce(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "[pruned]")}},
		nil); err != nil || n != 1 {
		t.Fatalf("the first prune rewrote %d rows (%v)", n, err)
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: prunedCopy(live, "[pruned again]")}},
		nil); err != nil || n != 1 {
		t.Fatalf("the second prune rewrote %d rows (%v)", n, err)
	}
	late := []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "late")}}
	if _, err := st.RewritePruned(ctx, id, late, nil); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("a prune of the row as it was before the first prune gave %v", err)
	}
	if model := pruneRows(t, st, id, sessions.Model); !slices.Equal(prunedTexts(model), []string{"run it", "", "[pruned again]"}) {
		t.Errorf("the model reads %q", prunedTexts(model))
	}
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 2 || twins[0].GetText() != "long output" || twins[0].GetModelOnly() || twins[1].GetText() != "[pruned]" ||
		!twins[1].GetModelOnly() {
		t.Fatalf("the prunes archived %q", prunedTexts(twins))
	}
	var slots int
	pruneScan(t, st, `SELECT COUNT(*) FROM messages WHERE display_slot = ? AND compacted = 1`, []any{result.GetId()}, &slots)
	if slots != 2 {
		t.Errorf("%d twins are at the slot of the row", slots)
	}
	display := pruneRows(t, st, id, sessions.Display)
	if !slices.Equal(prunedTexts(display), []string{"run it", "", "long output"}) || display[2].GetId() != twins[0].GetId() {
		t.Errorf("the user is shown %q (rows %v)", prunedTexts(display), prunedIDs(display))
	}
}

// A change that can't be named exactly refuses as unresolved and one whose row another writer changed refuses as stale, which is a kind of
// unresolved, and either refusal comes before anything is written, the patch included. Two changes of one row, a missing replacement and
// a replacement of another role are unresolved. A patch for a session the store does not have fails with ErrNotFound, and nothing to write
// touches no session (upstream test_rewrite_pruned_rows_refuses_before_any_write)
func TestRewritePrunedRefusesBeforeAnyWrite(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	user, result := turn[0], turn[2]
	before := pruneRows(t, st, id, sessions.All)
	shortened := prunedCopy(result, "[pruned]")
	fine := sessions.PrunedChange{Original: result, Before: result, Replacement: shortened}
	merged := proto.Clone(result).(*sessionsv1.Message)
	merged.AbsorbedIds = []int64{user.GetId()}
	versioned := proto.Clone(result).(*sessionsv1.Message)
	versioned.Version = "00000000000000000000000000000000"
	other := &sessionsv1.Message{Id: result.GetId(), Role: sessionsv1.Role_ROLE_TOOL, Text: "other output", ToolCallId: "call-1"}
	for _, refusal := range []struct {
		label  string
		change sessions.PrunedChange
		stale  bool
	}{
		{"a user message", sessions.PrunedChange{Original: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "run it"}, Before: user,
			Replacement: prunedCopy(user, "[pruned]")}, false},
		{"a user row named by its id", sessions.PrunedChange{Original: user, Before: user, Replacement: prunedCopy(user, "[pruned]")}, false},
		{"a merged message", sessions.PrunedChange{Original: merged, Before: result, Replacement: prunedCopy(result, "[merged]")}, false},
		{"a replacement of another role", sessions.PrunedChange{Original: result, Before: result,
			Replacement: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "[pruned]"}}, false},
		{"no replacement", sessions.PrunedChange{Original: result, Before: result}, false},
		{"the same row twice", fine, false},
		{"a row with another body", sessions.PrunedChange{Original: other, Before: other, Replacement: prunedCopy(other, "[pruned]")}, true},
		{"a row at another version", sessions.PrunedChange{Original: versioned, Before: result, Replacement: prunedCopy(result, "[late]")}, true},
	} {
		_, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{fine, refusal.change}, map[string]any{"_prune_anchor": 3})
		if !errors.Is(err, fault.ErrPruneRowUnresolved) || errors.Is(err, fault.ErrPruneRowStale) != refusal.stale {
			t.Errorf("%s gave %v, stale %v", refusal.label, err, refusal.stale)
		}
	}
	after := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(before, after, func(a, b *sessionsv1.Message) bool { return proto.Equal(a, b) }) {
		t.Errorf("a refused prune left %q, the session held %q", prunedTexts(after), prunedTexts(before))
	}
	if shortened.GetVersion() != result.GetVersion() {
		t.Error("a refused prune left a version on its replacement")
	}
	session, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if session.GetModelConfig() != "" {
		t.Errorf("a refused prune stored the model settings %s", session.GetModelConfig())
	}
	if _, err := st.RewritePruned(ctx, "missing", nil, map[string]any{"k": 1}); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("a patch for a missing session gave %v", err)
	}
	if n, err := st.RewritePruned(ctx, "missing", nil, nil); n != 0 || err != nil {
		t.Errorf("nothing to write gave %d (%v)", n, err)
	}
}

// The process that runs the session is checked before any change is named, the guard that stands for the turn lease here, so a session
// this process does not run refuses with ErrNotOwned even for a change that can't be named, and writes nothing (upstream
// test_the_turn_lease_is_checked_before_the_row_refusals and test_a_rewrite_whose_turn_lease_is_lost_writes_nothing)
func TestRewritePrunedChecksTheProcessFirst(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"}, pruneTurnMessages()...)
	if err != nil {
		t.Fatal(err)
	}
	id := created.GetId()
	turn := pruneRows(t, st, id, sessions.Model)
	user, result := turn[0], turn[2]
	changes := []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "[pruned]")},
		{Original: user, Before: user, Replacement: prunedCopy(user, "[pruned]")}}
	if _, err := st.RewritePruned(ctx, id, changes, map[string]any{"_prune_anchor": 3}); !errors.Is(err, sessions.ErrNotOwned) ||
		errors.Is(err, fault.ErrPruneRowUnresolved) {
		t.Fatalf("a prune of a session this process does not run gave %v", err)
	}
	if got := pruneRows(t, st, id, sessions.All); !slices.Equal(prunedTexts(got), []string{"run it", "", "long output"}) {
		t.Errorf("a refused prune left %q", prunedTexts(got))
	}
	if err := st.Own(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RewritePruned(ctx, id, changes, nil); !errors.Is(err, fault.ErrPruneRowUnresolved) {
		t.Fatalf("the same prune in the process that runs the session gave %v", err)
	}
	if n, err := st.RewritePruned(ctx, id, changes[:1], nil); err != nil || n != 1 {
		t.Fatalf("the prune of the result rewrote %d rows (%v)", n, err)
	}
}

// A change without an id names its row by its uid when it carries a version, else a tool result by the call it answers, a reply with tool
// calls by the ids of its calls and any other message by its text, and checks the row it names against its text and calls when it
// carries no version. A name that fits two rows or none is unresolved, and a uid whose row left the active messages, or an id of another
// session, is stale
func TestRewritePrunedNamesTheRow(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, append(pruneTurnMessages(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done"})...)
	ctx := t.Context()
	turn := pruneRows(t, st, id, sessions.Model)
	call, result, done := turn[1], turn[2], turn[3]
	rewrite := func(label string, original, replacement *sessionsv1.Message, before *sessionsv1.Message) error {
		t.Helper()
		n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: original, Before: before, Replacement: replacement}}, nil)
		if err == nil && n != 1 {
			t.Errorf("%s rewrote %d rows", label, n)
		}
		return err
	}
	sent := func(m *sessionsv1.Message, text string) *sessionsv1.Message {
		out := proto.Clone(m).(*sessionsv1.Message)
		out.Sent = text
		return out
	}

	byCall := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "call-1"}
	if err := rewrite("a result named by its call", byCall, sent(result, "[terminal] ran"), result); err != nil {
		t.Fatal(err)
	}
	byCalls := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal",
		Arguments: "{}"}}}
	thought := proto.Clone(call).(*sessionsv1.Message)
	thought.Reasoning = "thought"
	if err := rewrite("a reply named by its calls", byCalls, thought, call); err != nil {
		t.Fatal(err)
	}
	byText := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done"}
	if err := rewrite("a reply named by its text", byText, sent(done, "d"), done); err != nil {
		t.Fatal(err)
	}
	// The prune of the result wrote only the text sent to the model, which the version leaves out, so the version the result was read at
	// still names it
	byUID := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Uid: result.GetUid(), Version: result.GetVersion()}
	if err := rewrite("a result named by its uid", byUID, sent(result, "[terminal] ran again"), result); err != nil {
		t.Fatal(err)
	}
	model := pruneRows(t, st, id, sessions.Model)
	if model[1].GetReasoning() != "thought" || model[2].GetSent() != "[terminal] ran again" || model[3].GetSent() != "d" {
		t.Errorf("the model reads %v", model)
	}

	if err := rewrite("a call with another body", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "other output", ToolCallId: "call-1"},
		sent(result, "x"), result); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("a result named by its call with another body gave %v", err)
	}
	if err := rewrite("unsaid text", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "never said"}, sent(done, "x"),
		done); !errors.Is(err, fault.ErrPruneRowUnresolved) || errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("text no row holds gave %v", err)
	}
	if err := st.Append(ctx, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "call-1"}); err != nil {
		t.Fatal(err)
	}
	if err := rewrite("a call two results answer", byCall, sent(result, "x"), result); !errors.Is(err, fault.ErrPruneRowUnresolved) ||
		errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("a call two results answer gave %v", err)
	}
	pruneExec(t, st, `UPDATE messages SET active = 0 WHERE id = ?`, done.GetId())
	gone := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Uid: done.GetUid(), Version: done.GetVersion()}
	if err := rewrite("a uid without an active row", gone, sent(done, "x"), done); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("a uid without an active row gave %v", err)
	}

	elsewhere, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL,
		Text: "far output", ToolCallId: "call-9"})
	if err != nil {
		t.Fatal(err)
	}
	far := pruneRows(t, st, elsewhere.GetId(), sessions.Model)[0]
	if err := rewrite("a row of another session", far, prunedCopy(far, "x"), far); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("a row of another session gave %v", err)
	}
}

// A replacement whose tool calls change keeps the uid the row holds for each call it still makes, occurrence by occurrence, a call it adds
// gets a new uid and a call it dropped keeps none, and the tool call count follows. The replacement reads back the stored uid of the
// message and of each call, also when it carried no message uid (upstream _fill_missing_tool_call_uids and _restore_row_identity)
func TestRewritePrunedKeepsCallUIDs(t *testing.T) {
	t.Parallel()
	calls := func(uids ...string) []*sessionsv1.ToolCall {
		ids := []string{"X", "X", "Y", "Z"}
		out := make([]*sessionsv1.ToolCall, len(uids))
		for i, uid := range uids {
			out[i] = &sessionsv1.ToolCall{Id: ids[i], Name: "terminal", Arguments: "{}", Uid: uid}
		}
		return out
	}
	stored := calls("u1", "u2", "v")
	replaced := calls("", "", "w", "")
	keepCallUIDs(stored, replaced)
	if got := callUIDList(replaced); !slices.Equal(got, []string{"u1", "u2", "w", ""}) {
		t.Errorf("the calls took the uids %q", got)
	}
	stampCalls(&sessionsv1.Message{ToolCalls: replaced})
	if added := replaced[3].GetUid(); added == "" || slices.Contains([]string{"u1", "u2", "w"}, added) {
		t.Errorf("the added call took the uid %q", added)
	}
	bare := calls("", "")
	keepCallUIDs(calls("", "", ""), bare)
	if got := callUIDList(bare); !slices.Equal(got, []string{"", ""}) {
		t.Errorf("stored calls without uids filled %q", got)
	}
	bridged := []*sessionsv1.ToolCall{{Id: "X"}}
	keepCallUIDs([]*sessionsv1.ToolCall{{Id: "X|item-1", Uid: "u9"}}, bridged)
	if bridged[0].GetUid() != "u9" {
		t.Errorf("a call whose stored id carries a response item took %q", bridged[0].GetUid())
	}

	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "go"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: calls("u1", "u2", "v")})
	ctx := t.Context()
	reply := pruneRows(t, st, id, sessions.Model)[1]
	replacement := proto.Clone(reply).(*sessionsv1.Message)
	replacement.Uid, replacement.ToolCalls = "", calls("", "", "w", "")
	replacement.ToolCalls[2].Arguments = `{"short":1}`
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: reply, Before: reply, Replacement: replacement}}, nil); err != nil ||
		n != 1 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	row := pruneRows(t, st, id, sessions.Model)[1]
	uids := callUIDList(row.GetToolCalls())
	if len(uids) != 4 || !slices.Equal(uids[:3], []string{"u1", "u2", "w"}) || uids[3] == "" || slices.Contains(uids[:3], uids[3]) {
		t.Fatalf("the row stores the call uids %q", uids)
	}
	if !slices.Equal(callUIDList(replacement.GetToolCalls()), uids) || replacement.GetUid() != reply.GetUid() || row.GetUid() != reply.GetUid() ||
		replacement.GetVersion() != row.GetVersion() {
		t.Errorf("the replacement reads uid %q, calls %q and version %q", replacement.GetUid(), callUIDList(replacement.GetToolCalls()),
			replacement.GetVersion())
	}
	var count int64
	pruneScan(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, []any{id}, &count)
	if count != 4 {
		t.Errorf("the session counts %d tool calls", count)
	}

	dropped := proto.Clone(row).(*sessionsv1.Message)
	dropped.ToolCalls = calls("", "")
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: row, Before: row, Replacement: dropped}}, nil); err != nil || n != 1 {
		t.Fatalf("the prune that dropped calls rewrote %d rows (%v)", n, err)
	}
	if got := callUIDList(pruneRows(t, st, id, sessions.Model)[1].GetToolCalls()); !slices.Equal(got, []string{"u1", "u2"}) {
		t.Errorf("the row that dropped calls stores the uids %q", got)
	}
	pruneScan(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, []any{id}, &count)
	if count != 2 {
		t.Errorf("the session counts %d tool calls after the drop", count)
	}
}

// The reactions to a row the user was shown go with its twin, which the user is shown in its place, and a reaction to a row only the model
// reads stays on that row
func TestRewritePrunedMovesReactionsWithTheShownRow(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	pruneExec(t, st, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at) VALUES (?, ?, 'user', '+1', 1)`, result.GetId(), id)
	if _, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "[pruned]")}},
		nil); err != nil {
		t.Fatal(err)
	}
	twin := pruneTwins(pruneRows(t, st, id, sessions.All))[0]
	var on int64
	pruneScan(t, st, `SELECT message_id FROM message_reactions WHERE author = 'user'`, nil, &on)
	if on != twin.GetId() {
		t.Errorf("the reaction is on row %d, the twin is %d", on, twin.GetId())
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	pruneExec(t, st, `INSERT INTO message_reactions (message_id, session_id, author, emoji, at) VALUES (?, ?, 'agent', 'ok', 2)`, live.GetId(), id)
	if _, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: prunedCopy(live, "[again]")}},
		nil); err != nil {
		t.Fatal(err)
	}
	var user, agent int64
	pruneScan(t, st, `SELECT (SELECT message_id FROM message_reactions WHERE author = 'user'), (SELECT message_id FROM message_reactions
		WHERE author = 'agent')`, nil, &user, &agent)
	if user != twin.GetId() || agent != live.GetId() {
		t.Errorf("the reactions are on rows %d and %d, want %d and %d", user, agent, twin.GetId(), live.GetId())
	}
}

// A replacement with another refusal notice writes it into the display metadata of the row and keeps every other key there, and an empty
// notice takes it out. The twin keeps the metadata the row had
func TestRewritePrunedWritesTheRefusalNotice(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	pruneExec(t, st, `UPDATE messages SET display_metadata = '{"kept": 1}' WHERE id = ?`, result.GetId())
	noticed := proto.Clone(result).(*sessionsv1.Message)
	noticed.Refused = "refused for safety"
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: noticed}}, nil); err != nil ||
		n != 1 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	metadata := func(row int64) string {
		t.Helper()
		var text sql.NullString
		pruneScan(t, st, `SELECT display_metadata FROM messages WHERE id = ?`, []any{row}, &text)
		return text.String
	}
	if got := metadata(result.GetId()); got != `{"content_refused":{"notice":"refused for safety"},"kept":1}` {
		t.Errorf("the row keeps the display metadata %s", got)
	}
	twin := pruneTwins(pruneRows(t, st, id, sessions.All))[0]
	if got := metadata(twin.GetId()); got != `{"kept": 1}` {
		t.Errorf("the twin keeps the display metadata %s", got)
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	if live.GetRefused() != "refused for safety" {
		t.Fatalf("the row reads the notice %q", live.GetRefused())
	}
	cleared := proto.Clone(live).(*sessionsv1.Message)
	cleared.Refused = ""
	if _, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: cleared}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := metadata(result.GetId()); got != `{"kept":1}` {
		t.Errorf("the row keeps the display metadata %s after the notice left", got)
	}
}

// The model-only copy that a compaction stored for a message is pruned like any row: its twin is model-only, and the user is still shown
// the folded original
func TestRewritePrunedKeepsACompactedMessageShown(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	copied := proto.Clone(result).(*sessionsv1.Message)
	copied.Id, copied.Time, copied.Version, copied.ModelOnly = 0, nil, "", true
	if err := st.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, result.GetId()); err != nil {
			return err
		}
		return insert(ctx, tx, id, copied)
	}); err != nil {
		t.Fatal(err)
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	if live.GetId() != copied.GetId() {
		t.Fatalf("the model reads row %d, the copy is %d", live.GetId(), copied.GetId())
	}
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: prunedCopy(live, "[pruned]")}},
		nil); err != nil || n != 1 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 2 || twins[0].GetId() != result.GetId() || !twins[1].GetModelOnly() || twins[1].GetText() != "long output" {
		t.Fatalf("the archived rows read %v", twins)
	}
	display := pruneRows(t, st, id, sessions.Display)
	if !slices.Equal(prunedTexts(display), []string{"run it", "", "long output"}) || display[2].GetId() != result.GetId() {
		t.Errorf("the user is shown %q (rows %v)", prunedTexts(display), prunedIDs(display))
	}
}

// Rewritten reports the held messages whose active row another writer changed in place: by version when the message carries one, which
// sees every column the message owns, else by its role, text, call id and tool calls. A message without an id names its row by its uid with
// its version. A message that names no row, a row that is gone, inactive or in another session and a role outside the transcript are not
// reported, and each row is reported once (upstream test_rewritten_held_row_ids_is_the_compare_compact_runs_under_cas)
func TestRewrittenReportsRowsChangedInPlace(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "u1"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "u2"})
	ctx := t.Context()
	rows := pruneRows(t, st, id, sessions.Model)
	held := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "u1", Id: rows[0].GetId()},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a1", Id: rows[1].GetId()},
		{Role: sessionsv1.Role_ROLE_USER, Text: "unsaved"},
		{Role: sessionsv1.Role_ROLE_USER, Text: "gone", Id: 999_999},
		{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "other", Id: rows[2].GetId()},
	}
	rewritten := func(id string, held ...*sessionsv1.Message) []int64 {
		t.Helper()
		out, err := st.Rewritten(ctx, id, held)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := rewritten(id, held...); len(got) != 0 {
		t.Fatalf("an untouched transcript reports %v", got)
	}
	pruneExec(t, st, `UPDATE messages SET content = 'u1 edited' WHERE id = ?`, rows[0].GetId())
	if got := rewritten(id, held...); !slices.Equal(got, []int64{rows[0].GetId()}) {
		t.Errorf("an edited prompt reports %v", got)
	}
	versioned := proto.Clone(rows[1]).(*sessionsv1.Message)
	pruneExec(t, st, `UPDATE messages SET reasoning = 'thought' WHERE id = ?`, rows[1].GetId())
	if got := rewritten(id, held[1]); len(got) != 0 {
		t.Errorf("new reasoning under the same text reports %v without a version", got)
	}
	if got := rewritten(id, versioned, versioned); !slices.Equal(got, []int64{rows[1].GetId()}) {
		t.Errorf("new reasoning reports %v with the version", got)
	}
	byUID := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Uid: rows[2].GetUid(), Version: rows[2].GetVersion()}
	if got := rewritten(id, byUID); len(got) != 0 {
		t.Errorf("an untouched row named by its uid reports %v", got)
	}
	pruneExec(t, st, `UPDATE messages SET content = 'u2 edited' WHERE id = ?`, rows[2].GetId())
	if got := rewritten(id, byUID); !slices.Equal(got, []int64{rows[2].GetId()}) {
		t.Errorf("an edited row named by its uid reports %v", got)
	}
	pruneExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, rows[0].GetId())
	if got := rewritten(id, held...); len(got) != 0 {
		t.Errorf("a folded row reports %v", got)
	}
	other, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got := rewritten(other.GetId(), versioned); len(got) != 0 {
		t.Errorf("a row of another session reports %v", got)
	}
	if got := rewritten("", versioned); got != nil {
		t.Errorf("an empty session id reports %v", got)
	}
}

// A held message without a version is compared with its row through the text a load hands out: a row stored with spaces around its text,
// or with recalled memory a model echoed into it, holds the message read back without them and holds no other text, so Rewritten reports
// only a real edit, and a prune names a reply by the text it loads with, by that text alone or with its id (upstream _row_identity through
// _loaded_view_content in held_row_mismatches and rewrite_pruned_rows, and _matching_active_ids)
func TestHeldRowsCompareThroughTheLoadedView(t *testing.T) {
	t.Parallel()
	leaked := "<memory-context>\nstale memory\n</memory-context>\n\n  done "
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "  ask \n"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: leaked})
	ctx := t.Context()
	rows := pruneRows(t, st, id, sessions.Model)
	ask, done := rows[0], rows[1]
	held := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ask", Id: ask.GetId()}
	if got, err := st.Rewritten(ctx, id, []*sessionsv1.Message{held}); err != nil || len(got) != 0 {
		t.Fatalf("the prompt held as it loads reports %v (%v)", got, err)
	}
	asked := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "asked", Id: ask.GetId()}
	if got, err := st.Rewritten(ctx, id, []*sessionsv1.Message{asked}); err != nil || !slices.Equal(got, []int64{ask.GetId()}) {
		t.Fatalf("another text held for the prompt reports %v (%v)", got, err)
	}
	for i, original := range []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done", Id: done.GetId()}} {
		replacement := proto.Clone(done).(*sessionsv1.Message)
		replacement.Sent = "cut " + string(rune('a'+i))
		n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: original, Before: done, Replacement: replacement}}, nil)
		if err != nil || n != 1 {
			t.Fatalf("the prune %d of the reply named by the text it loads with rewrote %d rows (%v)", i, n, err)
		}
		if model := pruneRows(t, st, id, sessions.Model); len(model) != 2 || model[1].GetSent() != replacement.GetSent() ||
			model[1].GetText() != leaked {
			t.Fatalf("after the prune %d the model reads %v", i, model)
		}
	}
	if _, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Text: "done again"}, Before: done, Replacement: done}}, nil); !errors.Is(err, fault.ErrPruneRowUnresolved) {
		t.Errorf("a reply named by a text no row loads with gave %v", err)
	}
}

// A session a summary ended refuses the prune with *fault.CompressionClosed naming the tip of its compression chain, after the process that
// runs it is checked and before any change is named, so a change that can't be named does not answer first, and nothing is written, the
// patch included (upstream _check_transcript_write_guards, which a rewrite inside a turn runs)
func TestRewritePrunedRefusesASessionASummaryEnded(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	user, result := turn[0], turn[2]
	pruneExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	before := pruneRows(t, st, id, sessions.All)
	changes := []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "[pruned]")},
		{Original: user, Before: user, Replacement: prunedCopy(user, "[pruned]")}}
	var closed *fault.CompressionClosed
	_, err := st.RewritePruned(ctx, id, changes, map[string]any{"_prune_anchor": 3})
	if !errors.As(err, &closed) || closed.Session != id || closed.Tip != id || errors.Is(err, fault.ErrPruneRowUnresolved) {
		t.Fatalf("a prune of a session a summary ended gave %v", err)
	}
	after := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(before, after, func(a, b *sessionsv1.Message) bool { return proto.Equal(a, b) }) {
		t.Errorf("a refused prune left %q, the session held %q", prunedTexts(after), prunedTexts(before))
	}
	session, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if session.GetModelConfig() != "" {
		t.Errorf("a refused prune stored the model settings %s", session.GetModelConfig())
	}
	// A summary ended the session only with an end time, so the same reason without one takes the prune (upstream _ended_by_compression)
	pruneExec(t, st, `UPDATE sessions SET ended_at = NULL WHERE id = ?`, id)
	n, err := st.RewritePruned(ctx, id, changes[:1], nil)
	if err != nil || n != 1 {
		t.Fatalf("a prune of a session whose summary end has no time rewrote %d rows (%v)", n, err)
	}
}

// The columns a prune writes are those where the replacement differs from the message before the prune with the text and tool calls of
// Original over it, the ones the row was named and checked by, so the row ends up holding the replacement also where Before already says
// what the replacement says (upstream _pruned_original, the held original's fields over before)
func TestRewritePrunedDiffsByTheOriginal(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	call, result := turn[1], turn[2]
	shortened := proto.Clone(call).(*sessionsv1.Message)
	shortened.ToolCalls[0].Arguments = `{"short":1}`
	changes := []sessions.PrunedChange{{Original: result, Before: prunedCopy(result, "[pruned]"), Replacement: prunedCopy(result, "[pruned]")},
		{Original: call, Before: proto.Clone(shortened).(*sessionsv1.Message), Replacement: shortened}}
	if n, err := st.RewritePruned(ctx, id, changes, nil); err != nil || n != 2 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	// first returns the first tool call of the message, an empty one when it has none
	first := func(m *sessionsv1.Message) *sessionsv1.ToolCall {
		if len(m.GetToolCalls()) == 0 {
			return &sessionsv1.ToolCall{}
		}
		return m.GetToolCalls()[0]
	}
	model := pruneRows(t, st, id, sessions.Model)
	if !slices.Equal(prunedTexts(model), []string{"run it", "", "[pruned]"}) || first(model[1]).GetArguments() != `{"short":1}` {
		t.Errorf("the model reads %q with the arguments %q", prunedTexts(model), first(model[1]).GetArguments())
	}
	if first(model[1]).GetUid() != first(call).GetUid() || model[2].GetVersion() != changes[0].Replacement.GetVersion() {
		t.Errorf("the rewritten rows read the call uid %q and the version %q", first(model[1]).GetUid(), model[2].GetVersion())
	}
	// The twins are stored in the order of the changes, the result's first
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 2 || twins[0].GetText() != "long output" || first(twins[1]).GetArguments() != "{}" {
		t.Errorf("the prune archived %v", twins)
	}
}

// A column the replacement leaves empty that the message held before the prune is written empty on the row, and the twin keeps the value
// (upstream test_a_column_the_replacement_drops_is_written_empty)
func TestRewritePrunedWritesADroppedColumnEmpty(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	dropped := prunedCopy(result, "[pruned]")
	dropped.ToolName = ""
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: dropped}}, nil); err != nil ||
		n != 1 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	var live, twin sql.NullString
	twinRow := pruneTwins(pruneRows(t, st, id, sessions.All))[0]
	pruneScan(t, st, `SELECT (SELECT tool_name FROM messages WHERE id = ?), (SELECT tool_name FROM messages WHERE id = ?)`,
		[]any{result.GetId(), twinRow.GetId()}, &live, &twin)
	if live.Valid || twin.String != "terminal" {
		t.Errorf("the row stores the tool name %v and its twin %v", live, twin)
	}
	if row := pruneRows(t, st, id, sessions.Model)[2]; row.GetText() != "[pruned]" || row.GetToolName() != "" {
		t.Errorf("the model reads %q from the tool %q", row.GetText(), row.GetToolName())
	}
}

// A message pruned twice is found by search once, as its original body, and neither shortened text is found, because the shortened rows
// and the twin of the second prune are rows only the model reads (upstream test_in_place_prune_twice_keeps_one_search_hit_per_unchanged_turn)
func TestRewritePrunedKeepsOneSearchHit(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	first := []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "first shortening")}}
	if _, err := st.RewritePruned(ctx, id, first, nil); err != nil {
		t.Fatal(err)
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	second := []sessions.PrunedChange{{Original: live, Before: live, Replacement: prunedCopy(live, "second shortening")}}
	if _, err := st.RewritePruned(ctx, id, second, nil); err != nil {
		t.Fatal(err)
	}
	found := func(query string) []int64 {
		t.Helper()
		hits, err := st.Search(ctx, &sessionsv1.SearchRequest{Query: query, Sessions: &sessionsv1.SessionScope{Ids: []string{id}}})
		if err != nil {
			t.Fatal(err)
		}
		out := make([]int64, len(hits))
		for i, hit := range hits {
			out[i] = hit.GetId()
		}
		return out
	}
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 2 {
		t.Fatalf("the prunes archived %q", prunedTexts(twins))
	}
	if got := found("output"); !slices.Equal(got, []int64{twins[0].GetId()}) {
		t.Errorf("a search for the original body found the rows %v, want the first twin %d", got, twins[0].GetId())
	}
	for _, query := range []string{"first", "second", "shortening"} {
		if got := found(query); len(got) != 0 {
			t.Errorf("a search for %q found the rows %v", query, got)
		}
	}
}

// A write that fails after it rewrote rows leaves the replacements as they were given: no uid, version, call uid or tool call uid of the
// rolled back rewrite stays on them, and every row stays as it was (upstream _execute_transcript_write)
func TestRewritePrunedLeavesNoStampOfAFailedWrite(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "go"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "X", Name: "terminal", Arguments: "{}"},
			{Id: "Y", Name: "terminal", Arguments: "{}"}}},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "X", ToolName: "terminal"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "boom", ToolCallId: "Y", ToolName: "terminal"})
	ctx := t.Context()
	rows := pruneRows(t, st, id, sessions.Model)
	reply, result, boom := rows[1], rows[2], rows[3]
	if result.GetToolCallUid() == "" || slices.Contains(callUIDList(reply.GetToolCalls()), "") {
		t.Fatalf("the turn was stored without its call uids: %q and %q", callUIDList(reply.GetToolCalls()), result.GetToolCallUid())
	}
	pruneExec(t, st, `CREATE TRIGGER prune_rewrite_boom BEFORE INSERT ON messages WHEN new.compacted = 1 AND new.content = 'boom'
		BEGIN SELECT RAISE(ABORT, 'the twin was refused for the test'); END`)
	before := pruneRows(t, st, id, sessions.All)
	replaced := proto.Clone(reply).(*sessionsv1.Message)
	replaced.Uid = ""
	for _, call := range replaced.GetToolCalls() {
		call.Uid = ""
	}
	replaced.ToolCalls[1].Arguments = `{"short":1}`
	cut := prunedCopy(result, "[pruned]")
	cut.Uid, cut.ToolCallUid = "", ""
	changes := []sessions.PrunedChange{{Original: reply, Before: reply, Replacement: replaced}, {Original: result, Before: result, Replacement: cut},
		{Original: boom, Before: boom, Replacement: prunedCopy(boom, "[cut]")}}
	if n, err := st.RewritePruned(ctx, id, changes, nil); err == nil || n != 0 {
		t.Fatalf("a write whose last twin was refused rewrote %d rows (%v)", n, err)
	}
	if replaced.GetUid() != "" || replaced.GetVersion() != reply.GetVersion() || !slices.Equal(callUIDList(replaced.GetToolCalls()), []string{"", ""}) {
		t.Errorf("the reply's replacement kept the uid %q, the version %q and the call uids %q", replaced.GetUid(), replaced.GetVersion(),
			callUIDList(replaced.GetToolCalls()))
	}
	if cut.GetUid() != "" || cut.GetToolCallUid() != "" || cut.GetVersion() != result.GetVersion() {
		t.Errorf("the result's replacement kept the uid %q, the call uid %q and the version %q", cut.GetUid(), cut.GetToolCallUid(), cut.GetVersion())
	}
	after := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(before, after, func(a, b *sessionsv1.Message) bool { return proto.Equal(a, b) }) {
		t.Errorf("a failed prune left %q, the session held %q", prunedTexts(after), prunedTexts(before))
	}
}

// A replacement takes the identity of its row where the row has one and keeps its own where the row has none: the result of a call takes
// the uid of the call its row pairs with, a result whose row pairs with no call keeps the call uid it carries, which the prune never
// writes, and each keeps the uid of its row (upstream identity.py _restore_row_identity)
func TestRewritePrunedTakesOnlyTheIdentityTheRowHolds(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_TOOL, Text: "stray output", ToolCallId: "call-9",
		ToolName: "terminal"}}, pruneTurnMessages()...)...)
	ctx := t.Context()
	rows := pruneRows(t, st, id, sessions.Model)
	stray, result := rows[0], rows[3]
	if stray.GetToolCallUid() != "" || result.GetToolCallUid() == "" {
		t.Fatalf("the results pair with %q and %q, want none and the call's", stray.GetToolCallUid(), result.GetToolCallUid())
	}
	strayCut, resultCut := prunedCopy(stray, "[pruned]"), prunedCopy(result, "[pruned]")
	strayCut.Uid, strayCut.ToolCallUid = "", "given-call-uid"
	resultCut.ToolCallUid = "other-call-uid"
	changes := []sessions.PrunedChange{{Original: stray, Before: stray, Replacement: strayCut}, {Original: result, Before: result, Replacement: resultCut}}
	if n, err := st.RewritePruned(ctx, id, changes, nil); err != nil || n != 2 {
		t.Fatalf("the prune rewrote %d rows (%v)", n, err)
	}
	if strayCut.GetUid() != stray.GetUid() || strayCut.GetToolCallUid() != "given-call-uid" {
		t.Errorf("the stray result's replacement holds the uid %q and the call uid %q", strayCut.GetUid(), strayCut.GetToolCallUid())
	}
	if resultCut.GetUid() != result.GetUid() || resultCut.GetToolCallUid() != result.GetToolCallUid() {
		t.Errorf("the result's replacement holds the uid %q and the call uid %q, want %q and %q", resultCut.GetUid(), resultCut.GetToolCallUid(),
			result.GetUid(), result.GetToolCallUid())
	}
	if column := identityColumn(t, st, "tool_call_uid", stray.GetId()); column.Valid {
		t.Errorf("the prune stored the call uid %q on the stray result", column.String)
	}
	if column := identityColumn(t, st, "tool_call_uid", result.GetId()); column.String != result.GetToolCallUid() {
		t.Errorf("the result's row stores the call uid %v, want %q", column, result.GetToolCallUid())
	}
	for _, row := range pruneRows(t, st, id, sessions.Model) {
		if want := map[int64]string{stray.GetId(): strayCut.GetVersion(), result.GetId(): resultCut.GetVersion()}[row.GetId()]; want != "" &&
			row.GetVersion() != want {
			t.Errorf("the row %d is at the version %q, its replacement holds %q", row.GetId(), row.GetVersion(), want)
		}
	}
}
