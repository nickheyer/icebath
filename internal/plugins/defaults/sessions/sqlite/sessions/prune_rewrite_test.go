package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// pruneOwned opens a store with an owned session and initial messages, returning the store and session ID.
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

// pruneTurnMessages returns a user prompt, assistant tool call reply, and tool output message.
func pruneTurnMessages() []*sessionsv1.Message {
	return []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "run it"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: "{}"}}},
		{Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "call-1", ToolName: "terminal"},
	}
}

// pruneTurn opens an owned session containing a tool turn and returns the store, session ID, and model messages.
func pruneTurn(t *testing.T) (*store, string, []*sessionsv1.Message) {
	t.Helper()
	st, id := pruneOwned(t, pruneTurnMessages()...)
	return st, id, pruneRows(t, st, id, sessions.Model)
}

// pruneRows returns the session's messages for the specified view.
func pruneRows(t *testing.T, st *store, id string, view sessions.View) []*sessionsv1.Message {
	t.Helper()
	list, err := st.Messages(t.Context(), id, view)
	if err != nil {
		t.Fatal(err)
	}
	return list
}

// prunedCopy clones m with replaced text.
func prunedCopy(m *sessionsv1.Message, text string) *sessionsv1.Message {
	out := proto.Clone(m).(*sessionsv1.Message)
	out.Text = text
	return out
}

// pruneExec executes one SQL statement inside a write transaction.
func pruneExec(t *testing.T, st *store, statement string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// pruneScan queries one row and scans it into dest.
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

// pruneTwins returns compacted display twin messages in ID order.
func pruneTwins(list []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range list {
		if m.GetCompacted() {
			out = append(out, m)
		}
	}
	return out
}

// callUIDList returns the UID for each tool call.
func callUIDList(calls []*sessionsv1.ToolCall) []string {
	out := make([]string, len(calls))
	for i, call := range calls {
		out[i] = call.GetUid()
	}
	return out
}

// Verify RewritePruned updates changed rows in place as model-only, preserves display twins,
// ignores no-op changes, patches model config, preserves counts, and advances transcript_revision.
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
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	if shortened.GetVersion() == "" || shortened.GetVersion() == result.GetVersion() {
		t.Errorf("replacement version = %q, previously %q", shortened.GetVersion(), result.GetVersion())
	}
	if kept.GetVersion() != call.GetVersion() {
		t.Error("unchanged replacement stamped new version")
	}

	model := pruneRows(t, st, id, sessions.Model)
	if !slices.Equal(prunedIDs(model), prunedIDs(turn)) || !slices.Equal(prunedTexts(model), []string{"run it", "", "[pruned]"}) {
		t.Fatalf("model messages = %v %q", prunedIDs(model), prunedTexts(model))
	}
	if !model[2].GetModelOnly() || model[1].GetModelOnly() || model[2].GetVersion() != shortened.GetVersion() {
		t.Errorf("rewritten row model_only = %v, version = %q, replacement = %q", model[2].GetModelOnly(), model[2].GetVersion(),
			shortened.GetVersion())
	}
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 1 {
		t.Fatalf("archived %d twins, want 1", len(twins))
	}
	twin := twins[0]
	if twin.GetText() != "long output" || twin.GetModelOnly() || twin.GetUid() != result.GetUid() || twin.GetVersion() != result.GetVersion() {
		t.Errorf("twin text = %q, model_only = %v, uid = %q, version = %q", twin.GetText(), twin.GetModelOnly(), twin.GetUid(), twin.GetVersion())
	}
	var twinSlot, liveSlot sql.NullInt64
	pruneScan(t, st, `SELECT (SELECT display_slot FROM messages WHERE id = ?), (SELECT display_slot FROM messages WHERE id = ?)`,
		[]any{twin.GetId(), result.GetId()}, &twinSlot, &liveSlot)
	if !twinSlot.Valid || twinSlot.Int64 != result.GetId() || liveSlot.Valid {
		t.Errorf("display slots: twin = %v, live = %v, want %d and NULL", twinSlot, liveSlot, result.GetId())
	}

	display := pruneRows(t, st, id, sessions.Display)
	if !slices.Equal(prunedTexts(display), []string{"run it", "", "long output"}) || display[2].GetId() != twin.GetId() {
		t.Errorf("display messages = %q (rows %v)", prunedTexts(display), prunedIDs(display))
	}
	if shown, err := st.Shown(ctx, id); err != nil || shown != 3 {
		t.Errorf("Shown = %d (%v)", shown, err)
	}
	session, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal([]byte(session.GetModelConfig()), &config); err != nil || config["_prune_anchor"] != float64(3) {
		t.Errorf("model_config = %s (%v)", session.GetModelConfig(), err)
	}
	var messages, calls, moved int64
	pruneScan(t, st, `SELECT message_count, tool_call_count, transcript_revision FROM sessions WHERE id = ?`, []any{id}, &messages, &calls, &moved)
	if messages != 3 || calls != 1 {
		t.Errorf("session counts: messages = %d, tool_calls = %d", messages, calls)
	}
	if moved == revision {
		t.Error("transcript_revision did not advance")
	}
}

// Verify a second prune of an already-pruned row leaves a model-only twin while preserving the original display twin,
// and rejects stale pre-first-prune versions.
func TestRewritePrunedTwiceShowsTheOriginalOnce(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "[pruned]")}},
		nil); err != nil || n != 1 {
		t.Fatalf("first prune rewrote %d rows (%v)", n, err)
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: prunedCopy(live, "[pruned again]")}},
		nil); err != nil || n != 1 {
		t.Fatalf("second prune rewrote %d rows (%v)", n, err)
	}
	late := []sessions.PrunedChange{{Original: result, Before: result, Replacement: prunedCopy(result, "late")}}
	if _, err := st.RewritePruned(ctx, id, late, nil); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("stale prune error = %v, want ErrPruneRowStale", err)
	}
	if model := pruneRows(t, st, id, sessions.Model); !slices.Equal(prunedTexts(model), []string{"run it", "", "[pruned again]"}) {
		t.Errorf("model messages = %q", prunedTexts(model))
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

// Verify unresolved and stale change errors roll back before any row or config write.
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
		{"user message", sessions.PrunedChange{Original: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "run it"}, Before: user,
			Replacement: prunedCopy(user, "[pruned]")}, false},
		{"user row by id", sessions.PrunedChange{Original: user, Before: user, Replacement: prunedCopy(user, "[pruned]")}, false},
		{"merged message", sessions.PrunedChange{Original: merged, Before: result, Replacement: prunedCopy(result, "[merged]")}, false},
		{"role mismatch", sessions.PrunedChange{Original: result, Before: result,
			Replacement: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "[pruned]"}}, false},
		{"missing replacement", sessions.PrunedChange{Original: result, Before: result}, false},
		{"duplicate row", fine, false},
		{"mismatched body", sessions.PrunedChange{Original: other, Before: other, Replacement: prunedCopy(other, "[pruned]")}, true},
		{"stale version", sessions.PrunedChange{Original: versioned, Before: result, Replacement: prunedCopy(result, "[late]")}, true},
	} {
		_, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{fine, refusal.change}, map[string]any{"_prune_anchor": 3})
		if !errors.Is(err, fault.ErrPruneRowUnresolved) || errors.Is(err, fault.ErrPruneRowStale) != refusal.stale {
			t.Errorf("%s error = %v, want stale=%v", refusal.label, err, refusal.stale)
		}
	}
	after := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(before, after, func(a, b *sessionsv1.Message) bool { return proto.Equal(a, b) }) {
		t.Errorf("refused rewrite changed messages to %q, want %q", prunedTexts(after), prunedTexts(before))
	}
	if shortened.GetVersion() != result.GetVersion() {
		t.Error("refused rewrite updated replacement version")
	}
	session, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if session.GetModelConfig() != "" {
		t.Errorf("refused rewrite stored model_config %s", session.GetModelConfig())
	}
	if _, err := st.RewritePruned(ctx, "missing", nil, map[string]any{"k": 1}); !errors.Is(err, sessions.ErrNotFound) {
		t.Errorf("missing session patch error = %v, want ErrNotFound", err)
	}
	if n, err := st.RewritePruned(ctx, "missing", nil, nil); n != 0 || err != nil {
		t.Errorf("no-op RewritePruned = %d, %v, want 0, nil", n, err)
	}
}

// Verify session ownership is checked before row resolution so unowned sessions fail with ErrNotOwned.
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
		t.Fatalf("unowned session rewrite error = %v, want ErrNotOwned", err)
	}
	if got := pruneRows(t, st, id, sessions.All); !slices.Equal(prunedTexts(got), []string{"run it", "", "long output"}) {
		t.Errorf("refused rewrite modified messages: %q", prunedTexts(got))
	}
	if err := st.Own(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RewritePruned(ctx, id, changes, nil); !errors.Is(err, fault.ErrPruneRowUnresolved) {
		t.Fatalf("owned session rewrite error = %v, want ErrPruneRowUnresolved", err)
	}
	if n, err := st.RewritePruned(ctx, id, changes[:1], nil); err != nil || n != 1 {
		t.Fatalf("result rewrite = %d, %v, want 1, nil", n, err)
	}
}

// Verify row matching fallback rules (versioned UID, tool call ID, assistant call IDs, text) and stale/unresolved refusals.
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
	// Sent-only edits do not change version, so the original UID+version still matches the row.
	byUID := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Uid: result.GetUid(), Version: result.GetVersion()}
	if err := rewrite("result by uid", byUID, sent(result, "[terminal] ran again"), result); err != nil {
		t.Fatal(err)
	}
	model := pruneRows(t, st, id, sessions.Model)
	if model[1].GetReasoning() != "thought" || model[2].GetSent() != "[terminal] ran again" || model[3].GetSent() != "d" {
		t.Errorf("model messages = %v", model)
	}

	if err := rewrite("call with mismatched body", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "other output", ToolCallId: "call-1"},
		sent(result, "x"), result); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("call-matched row with mismatched body error = %v, want ErrPruneRowStale", err)
	}
	if err := rewrite("unmatched text", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "never seen"}, sent(done, "x"),
		done); !errors.Is(err, fault.ErrPruneRowUnresolved) || errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("unmatched text error = %v, want ErrPruneRowUnresolved", err)
	}
	if err := st.Append(ctx, id, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "call-1"}); err != nil {
		t.Fatal(err)
	}
	if err := rewrite("ambiguous call id", byCall, sent(result, "x"), result); !errors.Is(err, fault.ErrPruneRowUnresolved) ||
		errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("ambiguous call id error = %v, want ErrPruneRowUnresolved", err)
	}
	pruneExec(t, st, `UPDATE messages SET active = 0 WHERE id = ?`, done.GetId())
	gone := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Uid: done.GetUid(), Version: done.GetVersion()}
	if err := rewrite("inactive uid", gone, sent(done, "x"), done); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("inactive uid error = %v, want ErrPruneRowStale", err)
	}

	elsewhere, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL,
		Text: "far output", ToolCallId: "call-9"})
	if err != nil {
		t.Fatal(err)
	}
	far := pruneRows(t, st, elsewhere.GetId(), sessions.Model)[0]
	if err := rewrite("cross-session row", far, prunedCopy(far, "x"), far); !errors.Is(err, fault.ErrPruneRowStale) {
		t.Errorf("cross-session row error = %v, want ErrPruneRowStale", err)
	}
}

// Verify keepCallUIDs and RewritePruned preserve stored tool call UIDs per occurrence, assign new UIDs
// to added calls, update tool_call_count when calls are dropped, and restore message/call UIDs.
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
		t.Errorf("call UIDs = %q, want [u1 u2 w ]", got)
	}
	stampCalls(&sessionsv1.Message{ToolCalls: replaced})
	if added := replaced[3].GetUid(); added == "" || slices.Contains([]string{"u1", "u2", "w"}, added) {
		t.Errorf("added call UID = %q, want fresh non-empty UID", added)
	}
	bare := calls("", "")
	keepCallUIDs(calls("", "", ""), bare)
	if got := callUIDList(bare); !slices.Equal(got, []string{"", ""}) {
		t.Errorf("stored calls without UIDs populated %q", got)
	}
	bridged := []*sessionsv1.ToolCall{{Id: "X"}}
	keepCallUIDs([]*sessionsv1.ToolCall{{Id: "X|item-1", Uid: "u9"}}, bridged)
	if bridged[0].GetUid() != "u9" {
		t.Errorf("bridged call UID = %q, want u9", bridged[0].GetUid())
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
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	row := pruneRows(t, st, id, sessions.Model)[1]
	uids := callUIDList(row.GetToolCalls())
	if len(uids) != 4 || !slices.Equal(uids[:3], []string{"u1", "u2", "w"}) || uids[3] == "" || slices.Contains(uids[:3], uids[3]) {
		t.Fatalf("stored call UIDs = %q", uids)
	}
	if !slices.Equal(callUIDList(replacement.GetToolCalls()), uids) || replacement.GetUid() != reply.GetUid() || row.GetUid() != reply.GetUid() ||
		replacement.GetVersion() != row.GetVersion() {
		t.Errorf("replacement uid = %q, calls = %q, version = %q", replacement.GetUid(), callUIDList(replacement.GetToolCalls()),
			replacement.GetVersion())
	}
	var count int64
	pruneScan(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, []any{id}, &count)
	if count != 4 {
		t.Errorf("tool_call_count = %d, want 4", count)
	}

	dropped := proto.Clone(row).(*sessionsv1.Message)
	dropped.ToolCalls = calls("", "")
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: row, Before: row, Replacement: dropped}}, nil); err != nil || n != 1 {
		t.Fatalf("drop-calls rewrite rewrote %d rows (%v)", n, err)
	}
	if got := callUIDList(pruneRows(t, st, id, sessions.Model)[1].GetToolCalls()); !slices.Equal(got, []string{"u1", "u2"}) {
		t.Errorf("stored call UIDs after drop = %q, want [u1 u2]", got)
	}
	pruneScan(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, []any{id}, &count)
	if count != 2 {
		t.Errorf("tool_call_count after drop = %d, want 2", count)
	}
}

// Verify reactions on user-shown rows migrate to the display twin while reactions on model-only rows stay put.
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
		t.Errorf("user reaction message_id = %d, want twin %d", on, twin.GetId())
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
		t.Errorf("reaction message_ids = (%d, %d), want (%d, %d)", user, agent, twin.GetId(), live.GetId())
	}
}

// Verify refusal notices update display_metadata on the live row while preserving other keys and twin metadata.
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
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	metadata := func(row int64) string {
		t.Helper()
		var text sql.NullString
		pruneScan(t, st, `SELECT display_metadata FROM messages WHERE id = ?`, []any{row}, &text)
		return text.String
	}
	if got := metadata(result.GetId()); got != `{"content_refused":{"notice":"refused for safety"},"kept":1}` {
		t.Errorf("row display_metadata = %s", got)
	}
	twin := pruneTwins(pruneRows(t, st, id, sessions.All))[0]
	if got := metadata(twin.GetId()); got != `{"kept": 1}` {
		t.Errorf("twin display_metadata = %s", got)
	}
	live := pruneRows(t, st, id, sessions.Model)[2]
	if live.GetRefused() != "refused for safety" {
		t.Fatalf("row Refused = %q, want notice", live.GetRefused())
	}
	cleared := proto.Clone(live).(*sessionsv1.Message)
	cleared.Refused = ""
	if _, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: cleared}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := metadata(result.GetId()); got != `{"kept":1}` {
		t.Errorf("row display_metadata after clearing notice = %s", got)
	}
}

// Verify pruning a model-only compacted copy creates a model-only twin while keeping the original compacted row displayed.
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
		t.Fatalf("model row = %d, want copy %d", live.GetId(), copied.GetId())
	}
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: live, Before: live, Replacement: prunedCopy(live, "[pruned]")}},
		nil); err != nil || n != 1 {
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 2 || twins[0].GetId() != result.GetId() || !twins[1].GetModelOnly() || twins[1].GetText() != "long output" {
		t.Fatalf("archived rows = %v", twins)
	}
	display := pruneRows(t, st, id, sessions.Display)
	if !slices.Equal(prunedTexts(display), []string{"run it", "", "long output"}) || display[2].GetId() != result.GetId() {
		t.Errorf("display messages = %q (rows %v)", prunedTexts(display), prunedIDs(display))
	}
}

// Verify Rewritten detects active rows modified in place by version or content identity while skipping missing/inactive/foreign rows.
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
		t.Fatalf("untouched transcript reported %v", got)
	}
	pruneExec(t, st, `UPDATE messages SET content = 'u1 edited' WHERE id = ?`, rows[0].GetId())
	if got := rewritten(id, held...); !slices.Equal(got, []int64{rows[0].GetId()}) {
		t.Errorf("edited prompt reported %v", got)
	}
	versioned := proto.Clone(rows[1]).(*sessionsv1.Message)
	pruneExec(t, st, `UPDATE messages SET reasoning = 'thought' WHERE id = ?`, rows[1].GetId())
	if got := rewritten(id, held[1]); len(got) != 0 {
		t.Errorf("unversioned message reported %v after reasoning edit", got)
	}
	if got := rewritten(id, versioned, versioned); !slices.Equal(got, []int64{rows[1].GetId()}) {
		t.Errorf("versioned message reported %v after reasoning edit", got)
	}
	byUID := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Uid: rows[2].GetUid(), Version: rows[2].GetVersion()}
	if got := rewritten(id, byUID); len(got) != 0 {
		t.Errorf("untouched uid message reported %v", got)
	}
	pruneExec(t, st, `UPDATE messages SET content = 'u2 edited' WHERE id = ?`, rows[2].GetId())
	if got := rewritten(id, byUID); !slices.Equal(got, []int64{rows[2].GetId()}) {
		t.Errorf("edited uid message reported %v", got)
	}
	pruneExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, rows[0].GetId())
	if got := rewritten(id, held...); len(got) != 0 {
		t.Errorf("compacted row reported %v", got)
	}
	other, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got := rewritten(other.GetId(), versioned); len(got) != 0 {
		t.Errorf("cross-session row reported %v", got)
	}
	if got := rewritten("", versioned); got != nil {
		t.Errorf("empty session id reported %v", got)
	}
}

// Verify unversioned identity comparison strips whitespace and leaked memory blocks via loadedText.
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
		t.Fatalf("normalized prompt reported %v (%v)", got, err)
	}
	asked := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "asked", Id: ask.GetId()}
	if got, err := st.Rewritten(ctx, id, []*sessionsv1.Message{asked}); err != nil || !slices.Equal(got, []int64{ask.GetId()}) {
		t.Fatalf("changed prompt text reported %v (%v)", got, err)
	}
	for i, original := range []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "done", Id: done.GetId()}} {
		replacement := proto.Clone(done).(*sessionsv1.Message)
		replacement.Sent = "cut " + string(rune('a'+i))
		n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: original, Before: done, Replacement: replacement}}, nil)
		if err != nil || n != 1 {
			t.Fatalf("iteration %d rewrite count = %d (%v)", i, n, err)
		}
		if model := pruneRows(t, st, id, sessions.Model); len(model) != 2 || model[1].GetSent() != replacement.GetSent() ||
			model[1].GetText() != leaked {
			t.Fatalf("after iteration %d model messages = %v", i, model)
		}
	}
	if _, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Text: "done again"}, Before: done, Replacement: done}}, nil); !errors.Is(err, fault.ErrPruneRowUnresolved) {
		t.Errorf("unmatched loaded text error = %v, want ErrPruneRowUnresolved", err)
	}
}

// Verify compression-closed sessions fail with *fault.CompressionClosed before row resolution
// and reject writes when ended_at is set with EndCompression.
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
		t.Fatalf("compression-closed rewrite error = %v, want *fault.CompressionClosed", err)
	}
	after := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(before, after, func(a, b *sessionsv1.Message) bool { return proto.Equal(a, b) }) {
		t.Errorf("refused rewrite modified messages to %q, want %q", prunedTexts(after), prunedTexts(before))
	}
	session, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if session.GetModelConfig() != "" {
		t.Errorf("refused rewrite stored model_config %s", session.GetModelConfig())
	}
	// A compression end reason without ended_at is not considered closed.
	pruneExec(t, st, `UPDATE sessions SET ended_at = NULL WHERE id = ?`, id)
	n, err := st.RewritePruned(ctx, id, changes[:1], nil)
	if err != nil || n != 1 {
		t.Fatalf("unclosed session with compression end_reason rewrote %d rows (%v)", n, err)
	}
}

// Verify column diffs use Original's text and tool calls over Before so the replacement values win.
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
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	// Return the first tool call or an empty placeholder.
	first := func(m *sessionsv1.Message) *sessionsv1.ToolCall {
		if len(m.GetToolCalls()) == 0 {
			return &sessionsv1.ToolCall{}
		}
		return m.GetToolCalls()[0]
	}
	model := pruneRows(t, st, id, sessions.Model)
	if !slices.Equal(prunedTexts(model), []string{"run it", "", "[pruned]"}) || first(model[1]).GetArguments() != `{"short":1}` {
		t.Errorf("model messages = %q, first call args = %q", prunedTexts(model), first(model[1]).GetArguments())
	}
	if first(model[1]).GetUid() != first(call).GetUid() || model[2].GetVersion() != changes[0].Replacement.GetVersion() {
		t.Errorf("rewritten call uid = %q, version = %q", first(model[1]).GetUid(), model[2].GetVersion())
	}
	// Archived twins are created in changes slice order (result first).
	twins := pruneTwins(pruneRows(t, st, id, sessions.All))
	if len(twins) != 2 || twins[0].GetText() != "long output" || first(twins[1]).GetArguments() != "{}" {
		t.Errorf("archived twins = %v", twins)
	}
}

// Verify columns cleared by a replacement write NULL/empty to the live row while keeping the twin intact.
func TestRewritePrunedWritesADroppedColumnEmpty(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	ctx := t.Context()
	result := turn[2]
	dropped := prunedCopy(result, "[pruned]")
	dropped.ToolName = ""
	if n, err := st.RewritePruned(ctx, id, []sessions.PrunedChange{{Original: result, Before: result, Replacement: dropped}}, nil); err != nil ||
		n != 1 {
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	var live, twin sql.NullString
	twinRow := pruneTwins(pruneRows(t, st, id, sessions.All))[0]
	pruneScan(t, st, `SELECT (SELECT tool_name FROM messages WHERE id = ?), (SELECT tool_name FROM messages WHERE id = ?)`,
		[]any{result.GetId(), twinRow.GetId()}, &live, &twin)
	if live.Valid || twin.String != "terminal" {
		t.Errorf("tool_name columns: live = %v, twin = %v", live, twin)
	}
	if row := pruneRows(t, st, id, sessions.Model)[2]; row.GetText() != "[pruned]" || row.GetToolName() != "" {
		t.Errorf("model row = %q, tool_name = %q", row.GetText(), row.GetToolName())
	}
}

// Verify pruning a row twice preserves a single full-text search hit pointing to the original display twin.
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
		t.Fatalf("archived twins = %q", prunedTexts(twins))
	}
	if got := found("output"); !slices.Equal(got, []int64{twins[0].GetId()}) {
		t.Errorf("search('output') = %v, want first twin %d", got, twins[0].GetId())
	}
	for _, query := range []string{"first", "second", "shortening"} {
		if got := found(query); len(got) != 0 {
			t.Errorf("search(%q) = %v, want empty", query, got)
		}
	}
}

// Verify a mid-transaction write failure rolls back all changes and leaves caller replacement metadata unstamped.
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
		t.Fatalf("turn missing call UIDs: calls=%q result=%q", callUIDList(reply.GetToolCalls()), result.GetToolCallUid())
	}
	pruneExec(t, st, `CREATE TRIGGER prune_rewrite_boom BEFORE INSERT ON messages WHEN new.compacted = 1 AND new.content = 'boom'
		BEGIN SELECT RAISE(ABORT, 'twin rejected for test'); END`)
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
		t.Fatalf("failed rewrite returned (%d, %v), want (0, err)", n, err)
	}
	if replaced.GetUid() != "" || replaced.GetVersion() != reply.GetVersion() || !slices.Equal(callUIDList(replaced.GetToolCalls()), []string{"", ""}) {
		t.Errorf("reply replacement retained uid=%q version=%q call_uids=%q", replaced.GetUid(), replaced.GetVersion(),
			callUIDList(replaced.GetToolCalls()))
	}
	if cut.GetUid() != "" || cut.GetToolCallUid() != "" || cut.GetVersion() != result.GetVersion() {
		t.Errorf("result replacement retained uid=%q call_uid=%q version=%q", cut.GetUid(), cut.GetToolCallUid(), cut.GetVersion())
	}
	after := pruneRows(t, st, id, sessions.All)
	if !slices.EqualFunc(before, after, func(a, b *sessionsv1.Message) bool { return proto.Equal(a, b) }) {
		t.Errorf("rolled back rewrite modified rows to %q, want %q", prunedTexts(after), prunedTexts(before))
	}
}

// Verify replacements adopt stored row UID and paired tool call UID when present while preserving caller values when absent.
func TestRewritePrunedTakesOnlyTheIdentityTheRowHolds(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, append([]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_TOOL, Text: "stray output", ToolCallId: "call-9",
		ToolName: "terminal"}}, pruneTurnMessages()...)...)
	ctx := t.Context()
	rows := pruneRows(t, st, id, sessions.Model)
	stray, result := rows[0], rows[3]
	if stray.GetToolCallUid() != "" || result.GetToolCallUid() == "" {
		t.Fatalf("tool_call_uid = (%q, %q), want empty and non-empty", stray.GetToolCallUid(), result.GetToolCallUid())
	}
	strayCut, resultCut := prunedCopy(stray, "[pruned]"), prunedCopy(result, "[pruned]")
	strayCut.Uid, strayCut.ToolCallUid = "", "given-call-uid"
	resultCut.ToolCallUid = "other-call-uid"
	changes := []sessions.PrunedChange{{Original: stray, Before: stray, Replacement: strayCut}, {Original: result, Before: result, Replacement: resultCut}}
	if n, err := st.RewritePruned(ctx, id, changes, nil); err != nil || n != 2 {
		t.Fatalf("RewritePruned rewrote %d rows (%v)", n, err)
	}
	if strayCut.GetUid() != stray.GetUid() || strayCut.GetToolCallUid() != "given-call-uid" {
		t.Errorf("stray replacement uid=%q call_uid=%q", strayCut.GetUid(), strayCut.GetToolCallUid())
	}
	if resultCut.GetUid() != result.GetUid() || resultCut.GetToolCallUid() != result.GetToolCallUid() {
		t.Errorf("result replacement uid=%q call_uid=%q, want %q and %q", resultCut.GetUid(), resultCut.GetToolCallUid(),
			result.GetUid(), result.GetToolCallUid())
	}
	if column := identityColumn(t, st, "tool_call_uid", stray.GetId()); column.Valid {
		t.Errorf("stray row persisted tool_call_uid %q", column.String)
	}
	if column := identityColumn(t, st, "tool_call_uid", result.GetId()); column.String != result.GetToolCallUid() {
		t.Errorf("result row tool_call_uid = %v, want %q", column, result.GetToolCallUid())
	}
	for _, row := range pruneRows(t, st, id, sessions.Model) {
		if want := map[int64]string{stray.GetId(): strayCut.GetVersion(), result.GetId(): resultCut.GetVersion()}[row.GetId()]; want != "" &&
			row.GetVersion() != want {
			t.Errorf("row %d version = %q, replacement has %q", row.GetId(), row.GetVersion(), want)
		}
	}
}
