package sessions

import (
	"encoding/json"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// mendBatch runs AppendBatch with one write for the whole batch and fails the test on an error
func mendBatch(t *testing.T, st *store, id string, messages ...*sessionsv1.Message) []sessions.Outcome {
	t.Helper()
	outcomes, err := st.AppendBatch(t.Context(), id, 0, messages)
	if err != nil {
		t.Fatal(err)
	}
	if len(outcomes) != len(messages) {
		t.Fatalf("the batch of %d messages answered %d outcomes", len(messages), len(outcomes))
	}
	return outcomes
}

// mendRevision returns the transcript revision of the session
func mendRevision(t *testing.T, st *store, id string) int {
	t.Helper()
	return readCount(t, st, `SELECT transcript_revision FROM sessions WHERE id = ?`, id)
}

// mendRowCount returns how many rows of any state the session stores
func mendRowCount(t *testing.T, st *store, id string) int {
	t.Helper()
	return readCount(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id)
}

// A message read from the store carries its id and version. Sent again with an edit, it writes the edit over its row in place and answers
// the new version; sent again as it was read, it writes nothing; sent with a version the row no longer has, the row as stored is adopted
// and stays. A uid with a version names the newest active row of the uid the same way (upstream test_row_snapshot_contract.py)
func TestAppendBatchRepairsAndAdoptsByVersion(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "first"})
	read := pruneRows(t, st, id, sessions.Model)[1]
	edit := proto.CloneOf(read)
	edit.Text = "second"
	revision, rows := mendRevision(t, st, id), mendRowCount(t, st, id)
	got := mendBatch(t, st, id, edit)[0]
	if got.ID != read.GetId() || got.Disposition != sessions.BatchRepaired || got.Version == read.GetVersion() || got.Canonical != nil {
		t.Fatalf("the edit answered %+v, want row %d repaired with a new version", got, read.GetId())
	}
	stored := pruneRows(t, st, id, sessions.Model)[1]
	if stored.GetText() != "second" || stored.GetVersion() != got.Version || edit.GetVersion() != got.Version || edit.GetId() != read.GetId() {
		t.Fatalf("the row holds %q at version %s, the message %s", stored.GetText(), stored.GetVersion(), edit.GetVersion())
	}
	if mendRowCount(t, st, id) != rows || mendRevision(t, st, id) == revision {
		t.Fatalf("the repair stored a row or left the revision")
	}
	if !proto.Equal(edit.GetTime(), read.GetTime()) || readCount(t, st, `SELECT message_count FROM sessions WHERE id = ?`, id) != 2 {
		t.Errorf("the repaired message holds the time %v, want the row's %v, and the session counts its two rows once", edit.GetTime(), read.GetTime())
	}
	revision = mendRevision(t, st, id)
	if again := mendBatch(t, st, id, proto.CloneOf(stored))[0]; again.Disposition != sessions.BatchRepaired || again.ID != stored.GetId() ||
		mendRevision(t, st, id) != revision {
		t.Errorf("the row sent as it was read answered %+v and moved the revision", again)
	}
	stale := proto.CloneOf(read)
	stale.Text = "third"
	adopted := mendBatch(t, st, id, stale)[0]
	if adopted.Disposition != sessions.BatchAdopted || adopted.Canonical.GetText() != "second" || adopted.Canonical.GetVersion() != stored.GetVersion() ||
		stale.GetVersion() != stored.GetVersion() {
		t.Fatalf("the stale edit answered %+v", adopted)
	}
	if text := pruneRows(t, st, id, sessions.Model)[1].GetText(); text != "second" || mendRevision(t, st, id) != revision {
		t.Errorf("the adopted row holds %q, want the other writer's text kept", text)
	}
	byUID := proto.CloneOf(stored)
	byUID.Id, byUID.Text = 0, "fourth"
	if got := mendBatch(t, st, id, byUID)[0]; got.ID != stored.GetId() || got.Disposition != sessions.BatchRepaired || byUID.GetId() != stored.GetId() {
		t.Fatalf("a message named by uid and version answered %+v", got)
	}
	if text := pruneRows(t, st, id, sessions.Model)[1].GetText(); text != "fourth" || mendRowCount(t, st, id) != rows {
		t.Errorf("the row named by uid holds %q", text)
	}
}

// A message with an id and no version fills a blank reply with its text, takes the text of a reply another writer filled without writing
// it, and leaves a row of another role as it is. An id of another session or of a row of another role names nothing, so the message is
// stored as new (upstream resolve_and_repair_transcript_batch)
func TestAppendBatchNamesRowsByID(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "kept"})
	read := pruneRows(t, st, id, sessions.Model)
	rows := mendRowCount(t, st, id)
	fill := &sessionsv1.Message{Id: read[1].GetId(), Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "streamed"}
	if got := mendBatch(t, st, id, fill)[0]; got.Disposition != sessions.BatchRepaired || got.ID != read[1].GetId() || got.Version == read[1].GetVersion() {
		t.Fatalf("the blank reply answered %+v", got)
	}
	if n := readCount(t, st, `SELECT message_count FROM sessions WHERE id = ?`, id); n != 3 {
		t.Errorf("the session counts %d messages after the fill, want the 3 it holds", n)
	}
	filled := &sessionsv1.Message{Id: read[2].GetId(), Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "mine"}
	got := mendBatch(t, st, id, filled)[0]
	if got.Disposition != sessions.BatchAdopted || got.Canonical.GetText() != "kept" || got.Canonical.GetVersion() != "" || got.ID != read[2].GetId() ||
		got.Version != read[2].GetVersion() || filled.GetVersion() != read[2].GetVersion() || !proto.Equal(filled.GetTime(), read[2].GetTime()) {
		t.Fatalf("the filled reply answered %+v, want its stored text alone and the row's version and time", got)
	}
	user := &sessionsv1.Message{Id: read[0].GetId(), Role: sessionsv1.Role_ROLE_USER, Text: "other"}
	if got := mendBatch(t, st, id, user)[0]; got.Disposition != sessions.BatchRepaired || got.Canonical != nil || user.GetUid() != read[0].GetUid() {
		t.Fatalf("the user row answered %+v", got)
	}
	texts := []string{}
	for _, m := range pruneRows(t, st, id, sessions.Model) {
		texts = append(texts, m.GetText())
	}
	if want := []string{"q", "streamed", "kept"}; len(texts) != 3 || texts[0] != want[0] || texts[1] != want[1] || texts[2] != want[2] ||
		mendRowCount(t, st, id) != rows {
		t.Fatalf("the transcript is %q, want %q", texts, want)
	}
	wrongRole := &sessionsv1.Message{Id: read[0].GetId(), Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "new"}
	if got := mendBatch(t, st, id, wrongRole)[0]; got.Disposition != sessions.BatchAppended || got.ID == read[0].GetId() {
		t.Fatalf("a row id of another role answered %+v", got)
	}
	nowhere := &sessionsv1.Message{Id: read[2].GetId() + 999_999, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "aimed at nothing"}
	if got := mendBatch(t, st, id, nowhere)[0]; got.Disposition != sessions.BatchAppended || got.ID == read[2].GetId()+999_999 {
		t.Fatalf("a row id the store does not hold answered %+v", got)
	}
	other, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	foreign := &sessionsv1.Message{Id: read[2].GetId(), Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "copied"}
	if got := mendBatch(t, st, other.GetId(), foreign)[0]; got.Disposition != sessions.BatchAppended || got.ID == read[2].GetId() {
		t.Fatalf("a row id of another session answered %+v", got)
	}
}

// A restored message without an id or a version that replays an active row of its uid is not stored again: its text is compared with the
// row's text as a load hands it out, and a token count, call uids and a summary flag it left out stand for the row's. It takes the row
// state of that row. A restored message with other text is an edit and is stored (upstream test_restored_from_store_contract.py)
func TestAppendBatchSkipsRestoredReplays(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "  hello  "},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Tokens: 7, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "terminal", Arguments: "{}"}}})
	read := pruneRows(t, st, id, sessions.Model)
	rows := mendRowCount(t, st, id)
	prompt := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello", Uid: read[0].GetUid(), Restored: true}
	call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Uid: read[1].GetUid(), Restored: true,
		ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "terminal", Arguments: "{}"}}}
	outcomes := mendBatch(t, st, id, prompt, call)
	for i, got := range outcomes {
		if got.Disposition != sessions.BatchRepaired || got.ID != read[i].GetId() || got.Version != read[i].GetVersion() {
			t.Fatalf("restored message %d answered %+v", i, got)
		}
	}
	if mendRowCount(t, st, id) != rows || call.GetToolCalls()[0].GetUid() != read[1].GetToolCalls()[0].GetUid() || prompt.GetId() != read[0].GetId() {
		t.Fatalf("the restored messages were stored again or took no row state")
	}
	edited := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello!", Uid: read[0].GetUid(), Restored: true}
	if got := mendBatch(t, st, id, edited)[0]; got.Disposition != sessions.BatchAppended || mendRowCount(t, st, id) != rows+1 {
		t.Fatalf("an edited restored message answered %+v", got)
	}
}

// A repair never writes the uid of a call away: each call that lost its uid takes the uid the row holds for it, a call the message added
// gets a new uid, and the session counts the tool calls again. A display kind another writer stamped on the row is lent to a message that
// lacks it, and a typed ask goes with the text it was taken from
func TestAppendBatchRepairKeepsCallUIDsAndLendsTheDisplay(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "run"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "calling", ToolCalls: []*sessionsv1.ToolCall{
			{Id: "x", Name: "terminal", Arguments: "{}"}, {Id: "y", Name: "terminal", Arguments: "{}"}}})
	read := pruneRows(t, st, id, sessions.Model)
	reply := proto.CloneOf(read[1])
	if _, err := st.Restamp(t.Context(), id, sessionsv1.Role_ROLE_ASSISTANT, "calling", "steer", nil); err != nil {
		t.Fatal(err)
	}
	pruneExec(t, st, `UPDATE messages SET display_metadata = '{"typed_ask":"run","keep":1}' WHERE id = ?`, read[0].GetId())
	for _, call := range reply.GetToolCalls() {
		call.Uid = ""
	}
	reply.Text = "calling again"
	reply.ToolCalls = append(reply.ToolCalls, &sessionsv1.ToolCall{Id: "z", Name: "terminal", Arguments: "{}"})
	prompt := proto.CloneOf(read[0])
	prompt.Text = "run it"
	outcomes := mendBatch(t, st, id, prompt, reply)
	if got := outcomes[1]; got.Disposition != sessions.BatchRepaired || got.Canonical.GetDisplay() != "steer" || got.Canonical.GetText() != "" {
		t.Fatalf("the reply answered %+v, want the display kind lent", got)
	}
	stored := pruneRows(t, st, id, sessions.Model)
	calls := stored[1].GetToolCalls()
	if len(calls) != 3 || calls[0].GetUid() != read[1].GetToolCalls()[0].GetUid() || calls[1].GetUid() != read[1].GetToolCalls()[1].GetUid() ||
		calls[2].GetUid() == "" || reply.GetToolCalls()[2].GetUid() != calls[2].GetUid() {
		t.Fatalf("the stored calls are %v, want the kept uids and a new one", calls)
	}
	if n := readCount(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, id); n != 3 {
		t.Errorf("the session counts %d tool calls, want 3", n)
	}
	if got := fencedText(t, st, `SELECT COALESCE(display_metadata, '') FROM messages WHERE id = ?`, read[0].GetId()); got != `{"keep":1}` {
		t.Errorf("the rewritten prompt keeps the display metadata %s", got)
	}
}

// A message that names a row a compaction folded names the one active copy of it with the same stored columns, which takes the repair
func TestAppendBatchNamesTheActiveCopyOfAFoldedRow(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a"})
	read := pruneRows(t, st, id, sessions.Model)[1]
	pruneExec(t, st, `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name, effect_disposition, timestamp,
		token_count, finish_reason, reasoning, failed, payload, summary, api_content, display_kind, absorbed_message_uids, tool_call_uids,
		platform_message_id, observed, message_uid, display_slot) SELECT session_id, role, content, tool_calls, tool_call_id, tool_name,
		effect_disposition, timestamp + 5, token_count, finish_reason, reasoning, failed, payload, summary, api_content, display_kind,
		absorbed_message_uids, tool_call_uids, platform_message_id, observed, message_uid, id FROM messages WHERE id = ?`, read.GetId())
	pruneExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, read.GetId())
	edit := proto.CloneOf(read)
	edit.Text = "b"
	got := mendBatch(t, st, id, edit)[0]
	active := pruneRows(t, st, id, sessions.Model)
	if len(active) != 2 || got.ID != active[1].GetId() || got.ID == read.GetId() || active[1].GetText() != "b" || got.Disposition != sessions.BatchRepaired {
		t.Fatalf("the edit of the folded row answered %+v over %v", got, active)
	}
	if folded := fencedText(t, st, `SELECT content FROM messages WHERE id = ?`, read.GetId()); folded != "a" {
		t.Errorf("the folded row holds %q", folded)
	}
}

// The part of a row an append lent reaches a worker's annotation as the JSON object the wire carries, with the marker that names a part
func TestLendRowsWritesTheWireObjects(t *testing.T) {
	t.Parallel()
	notes := make([]workers.Annotation, 4)
	whole := &sessionsv1.Message{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "won", Version: "v4"}
	done := []rowOutcome{
		{Outcome: sessions.Outcome{Canonical: whole}, part: lentRow},
		{Outcome: sessions.Outcome{Canonical: &sessionsv1.Message{Text: "kept"}}, part: lentText},
		{Outcome: sessions.Outcome{Canonical: &sessionsv1.Message{Display: "steer", Refused: "no"}}, part: lentDisplay},
		{},
	}
	if err := lendRows(notes, done); err != nil {
		t.Fatal(err)
	}
	read := &sessionsv1.Message{}
	if err := protojson.Unmarshal(notes[0].Canonical, read); err != nil || !proto.Equal(read, whole) {
		t.Errorf("the whole row reads %s, %v", notes[0].Canonical, err)
	}
	for i, want := range []map[string]any{{"text": "kept", "_content_only": true}, {"display": "steer", "refused": "no", "_metadata_only": true}} {
		var got map[string]any
		if err := json.Unmarshal(notes[i+1].Canonical, &got); err != nil || len(got) != len(want) {
			t.Fatalf("part %d reads %s, %v", i+1, notes[i+1].Canonical, err)
		}
		for key, value := range want {
			if got[key] != value {
				t.Errorf("part %d holds %v under %s, want %v", i+1, got[key], key, value)
			}
		}
	}
	if notes[3].Canonical != nil {
		t.Errorf("an outcome that lent nothing set %s", notes[3].Canonical)
	}
}

// mendRestored returns the active messages of the session the way a restore hands them back across a wire: each keeps its uid and what it
// holds, without its id and version, and is marked Restored when restored is set
func mendRestored(t *testing.T, st *store, id string, restored bool) []*sessionsv1.Message {
	t.Helper()
	list := pruneRows(t, st, id, sessions.Model)
	for _, m := range list {
		m.Id, m.Version, m.Restored = 0, "", restored
	}
	return list
}

// A message that names its row with the row's version takes the display kind and refusal notice the row holds and it lacks, and a message
// that carries its own display kind leaves the row's as stored and is lent nothing. A reaction is no part of the row, so the version still
// holds after one, and a typed ask stays while the text it was taken from stays (upstream test_row_snapshot_contract.py)
func TestAppendBatchLendsOnlyTheDisplayTheMessageLacks(t *testing.T) {
	t.Parallel()
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ask", Refused: "refused for safety"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "draft", Display: "hidden"})
	read := pruneRows(t, st, id, sessions.Model)
	if _, found, err := st.React(t.Context(), id, read[1].GetId(), "+1", "user"); err != nil || !found {
		t.Fatalf("React = %v, %v", found, err)
	}
	draft := proto.CloneOf(read[1])
	draft.Text, draft.Display = "final", ""
	lent := mendBatch(t, st, id, draft)[0]
	if lent.Disposition != sessions.BatchRepaired || lent.Canonical.GetDisplay() != "hidden" || lent.Canonical.GetText() != "" ||
		lent.Canonical.GetRefused() != "" {
		t.Fatalf("the reply answered %+v, want the display kind alone lent", lent)
	}
	noted := proto.CloneOf(draft)
	noted.Text, noted.Display = "final again", "note"
	if kept := mendBatch(t, st, id, noted)[0]; kept.Disposition != sessions.BatchRepaired || kept.Canonical != nil {
		t.Fatalf("a reply with its own display kind answered %+v", kept)
	}
	if stored := pruneRows(t, st, id, sessions.Model)[1]; stored.GetText() != "final again" || stored.GetDisplay() != "hidden" {
		t.Errorf("the reply's row holds %q shown as %q, want the new text and the row's display kind", stored.GetText(), stored.GetDisplay())
	}
	pruneExec(t, st, `UPDATE messages SET display_metadata = json_set(display_metadata, '$.typed_ask', 'ask') WHERE id = ?`, read[0].GetId())
	ask := proto.CloneOf(read[0])
	ask.Refused = ""
	if got := mendBatch(t, st, id, ask)[0]; got.Disposition != sessions.BatchRepaired || got.Canonical.GetRefused() != "refused for safety" {
		t.Fatalf("the prompt answered %+v, want its refusal notice lent", got)
	}
	if asked := fencedText(t, st, `SELECT json_extract(display_metadata, '$.typed_ask') FROM messages WHERE id = ?`, read[0].GetId()); asked != "ask" {
		t.Errorf("a repair that kept the text left the typed ask %q", asked)
	}
}

// A message named by its uid and version without an id, rewritten with a token count of 0, writes over its row in place and keeps the
// stored token count, while the same message named by its id without a version adopts the reply's stored text. A fresh message that copies
// a stored uid carries no version and is not marked Restored, so it names no row and is stored (upstream test_unaddressed_rewrite_identity.py)
func TestAppendBatchKeepsTheStoredTokenCount(t *testing.T) {
	t.Parallel()
	for _, addressed := range []bool{false, true} {
		st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "before repair", Tokens: 42})
		read := pruneRows(t, st, id, sessions.Model)[0]
		replay := proto.CloneOf(read)
		replay.Text, replay.Tokens = "after repair", 0
		want := "after repair"
		if addressed {
			replay.Version, want = "", "before repair"
		} else {
			replay.Id = 0
		}
		mendBatch(t, st, id, replay)
		after := pruneRows(t, st, id, sessions.Model)
		if len(after) != 1 || after[0].GetId() != read.GetId() || after[0].GetUid() != read.GetUid() || after[0].GetText() != want ||
			after[0].GetTokens() != 42 {
			t.Errorf("addressed by id %v: the session holds %d rows, want row %d with %q and 42 tokens", addressed, len(after), read.GetId(), want)
		}
	}
	st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "same"})
	first := pruneRows(t, st, id, sessions.Model)[0]
	twin := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "same", Time: first.GetTime(), Uid: first.GetUid()}
	if got := mendBatch(t, st, id, twin)[0]; got.Disposition != sessions.BatchAppended || len(pruneRows(t, st, id, sessions.Model)) != 2 {
		t.Errorf("a fresh message with a copied uid answered %+v", got)
	}
}

// A copy of the stored messages handed back without the Restored mark is stored again, and so is a restored copy whose text sent to the
// model or provider records changed, and a restored copy of a row that was rewound, while a restored copy that replays its active row is
// not (upstream test_restored_from_store_contract.py and test_restored_row_reinsert_guard.py)
func TestAppendBatchStoresRestoredCopiesThatDiffer(t *testing.T) {
	t.Parallel()
	seeded := func() (*store, string) {
		return pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first turn"},
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "first reply", Sent: "first reply [wire]",
				Carriers: map[string][]byte{"items": []byte("enc-v1")}})
	}
	for _, c := range []struct {
		name   string
		marked bool
		edit   func(copies []*sessionsv1.Message)
		stored int
	}{
		{"without the mark", false, func([]*sessionsv1.Message) {}, 2},
		{"with new sent text", true, func(copies []*sessionsv1.Message) { copies[1].Sent = "first reply [wire v2]" }, 1},
		{"with new provider records", true, func(copies []*sessionsv1.Message) { copies[1].Carriers = map[string][]byte{"items": []byte("enc-v2")} }, 1},
		{"as read", true, func([]*sessionsv1.Message) {}, 0},
	} {
		st, id := seeded()
		copies := mendRestored(t, st, id, c.marked)
		c.edit(copies)
		appended := 0
		for _, got := range mendBatch(t, st, id, copies...) {
			if got.Disposition == sessions.BatchAppended {
				appended++
			}
		}
		if appended != c.stored || mendRowCount(t, st, id) != 2+c.stored {
			t.Errorf("a copy %s: the batch stored %d messages, want %d", c.name, appended, c.stored)
		}
	}
	st, id := seeded()
	copies := mendRestored(t, st, id, true)
	if _, err := st.Deactivate(t.Context(), id, pruneRows(t, st, id, sessions.Model)[1].GetId()); err != nil {
		t.Fatal(err)
	}
	outcomes := mendBatch(t, st, id, copies...)
	if outcomes[0].Disposition != sessions.BatchRepaired || outcomes[1].Disposition != sessions.BatchAppended {
		t.Fatalf("restored copies over a rewound reply answered %+v", outcomes)
	}
	if active := pruneRows(t, st, id, sessions.Model); len(active) != 2 || active[0].GetText() != "first turn" || active[1].GetText() != "first reply" {
		t.Errorf("the session holds %d active rows, want the turn and the reply stored again", len(active))
	}
}

// A repair writes what insert stores for the message: a result keeps no reasoning, and a call id, tool name, finish reason and reasoning
// holding bytes that are no UTF-8 are written with the replacement character, so the version the message takes is the one its row reads
// back with. A restored result replays its row whatever reasoning it carries, since storing it again would store none
func TestAppendBatchRewritesAsInsertStores(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	reply := proto.CloneOf(turn[1])
	reply.Reasoning, reply.FinishReason = "plan \xff b", "stop\xff"
	result := proto.CloneOf(turn[2])
	result.Text, result.Reasoning, result.ToolName = "short output", "thought", "term\xffinal"
	outcomes := mendBatch(t, st, id, reply, result)
	stored := pruneRows(t, st, id, sessions.Model)
	if stored[1].GetReasoning() != "plan � b" || stored[1].GetFinishReason() != "stop�" || reply.GetVersion() != stored[1].GetVersion() ||
		outcomes[0].Version != stored[1].GetVersion() {
		t.Errorf("the reply's row holds the reasoning %q and finish reason %q", stored[1].GetReasoning(), stored[1].GetFinishReason())
	}
	if stored[2].GetReasoning() != "" || stored[2].GetToolName() != "term�inal" || stored[2].GetText() != "short output" ||
		result.GetVersion() != stored[2].GetVersion() || outcomes[1].Version != stored[2].GetVersion() {
		t.Errorf("the result's row holds the reasoning %q and tool name %q", stored[2].GetReasoning(), stored[2].GetToolName())
	}
	again := proto.CloneOf(stored[2])
	again.Id, again.Version, again.Restored, again.Reasoning = 0, "", true, "carried along"
	if got := mendBatch(t, st, id, again)[0]; got.Disposition != sessions.BatchRepaired || got.ID != stored[2].GetId() || mendRowCount(t, st, id) != 3 {
		t.Errorf("a restored result with reasoning answered %+v", got)
	}
}

// The effect disposition of a result is a column the message owns: a repair that changes it writes it and moves the version, the same value
// sent again writes nothing, and a restored copy that holds another one is stored as new (upstream transcript_repair.py _OWNED_COLUMNS)
func TestAppendBatchOwnsTheEffectDisposition(t *testing.T) {
	t.Parallel()
	st, id, turn := pruneTurn(t)
	result := proto.CloneOf(turn[2])
	result.EffectDisposition = "unknown"
	if got := mendBatch(t, st, id, result)[0]; got.Disposition != sessions.BatchRepaired || got.Version == turn[2].GetVersion() {
		t.Fatalf("the repair answered %+v", got)
	}
	stored := pruneRows(t, st, id, sessions.Model)[2]
	if stored.GetEffectDisposition() != "unknown" || stored.GetVersion() != result.GetVersion() {
		t.Fatalf("the row holds the effect disposition %q at version %s", stored.GetEffectDisposition(), stored.GetVersion())
	}
	none := proto.CloneOf(stored)
	none.EffectDisposition = "none"
	got := mendBatch(t, st, id, none)[0]
	stored = pruneRows(t, st, id, sessions.Model)[2]
	if got.Disposition != sessions.BatchRepaired || stored.GetEffectDisposition() != "none" || got.Version != stored.GetVersion() ||
		got.Version == result.GetVersion() {
		t.Fatalf("the repair to none answered %+v, the row holds %q at version %s", got, stored.GetEffectDisposition(), stored.GetVersion())
	}
	revision := mendRevision(t, st, id)
	if got := mendBatch(t, st, id, proto.CloneOf(stored))[0]; got.Version != stored.GetVersion() || mendRevision(t, st, id) != revision {
		t.Errorf("the same effect disposition sent again answered %+v and moved the revision", got)
	}
	again := proto.CloneOf(stored)
	again.Id, again.Version, again.Restored, again.EffectDisposition = 0, "", true, "unknown"
	if got := mendBatch(t, st, id, again)[0]; got.Disposition != sessions.BatchAppended {
		t.Errorf("a restored copy with another effect disposition answered %+v", got)
	}
}

// A message that names a folded row takes its active copy only when the copy also holds the row's effect disposition, a column the message
// owns, and its refusal notice, admission and once key, the parts of the display metadata a copy keeps. A copy that differs in one of them
// is not that row's copy, so the repair lands on the folded row it named and the copy keeps its text (upstream _active_message_row)
func TestAppendBatchTakesOnlyAnExactCopyOfAFoldedRow(t *testing.T) {
	t.Parallel()
	for _, differs := range []string{
		"",
		`display_metadata = '{"content_refused":{"notice":"refused"}}'`,
		`admission = 'adm-other'`,
		`once_key = 'completion:other'`,
		`effect_disposition = 'unknown'`,
	} {
		st, id := pruneOwned(t, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
			&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a"})
		read := pruneRows(t, st, id, sessions.Model)[1]
		pruneExec(t, st, `INSERT INTO messages (session_id, role, content, tool_calls, tool_call_id, tool_name, effect_disposition, timestamp,
			token_count, finish_reason, reasoning, failed, payload, summary, api_content, display_kind, display_metadata, absorbed_message_uids,
			tool_call_uids, tool_call_uid, platform_message_id, observed, admission, once_key, message_uid, display_slot) SELECT session_id, role,
			content, tool_calls, tool_call_id, tool_name, effect_disposition, timestamp, token_count, finish_reason, reasoning, failed, payload,
			summary, api_content, display_kind, display_metadata, absorbed_message_uids, tool_call_uids, tool_call_uid, platform_message_id,
			observed, admission, once_key, message_uid, id FROM messages WHERE id = ?`, read.GetId())
		if differs != "" {
			pruneExec(t, st, `UPDATE messages SET `+differs+` WHERE id = (SELECT MAX(id) FROM messages WHERE session_id = ?)`, id)
		}
		pruneExec(t, st, `UPDATE messages SET active = 0, compacted = 1 WHERE id = ?`, read.GetId())
		edit := proto.CloneOf(read)
		edit.Text = "b"
		got := mendBatch(t, st, id, edit)[0]
		active := pruneRows(t, st, id, sessions.Model)
		folded := fencedText(t, st, `SELECT content FROM messages WHERE id = ?`, read.GetId())
		switch {
		case len(active) != 2 || got.Disposition != sessions.BatchRepaired:
			t.Errorf("with the copy's %q the edit answered %+v over %d active rows", differs, got, len(active))
		case differs == "" && (got.ID != active[1].GetId() || active[1].GetText() != "b" || folded != "a"):
			t.Errorf("the edit of a folded row with its exact copy answered %+v, the copy holds %q", got, active[1].GetText())
		case differs != "" && (got.ID != read.GetId() || active[1].GetText() != "a" || folded != "b"):
			t.Errorf("with the copy's %s the edit answered %+v, the copy holds %q and the folded row %q", differs, got, active[1].GetText(), folded)
		}
	}
}
