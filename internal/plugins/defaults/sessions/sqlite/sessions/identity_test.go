package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/export"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The id a call pairs by is cut at its first |, and a result names a call by the whole id or by any part of it
func TestCallSpellings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ id, pairs string }{{" call-1|item-9 ", "call-1"}, {"call-1", "call-1"}, {"|item-9", "|item-9"}, {"  ", ""}} {
		if got := callID(c.id); got != c.pairs {
			t.Errorf("callID(%q) = %q, want %q", c.id, got, c.pairs)
		}
	}
	if got := callSpellings(" call-1|item-9| "); !slices.Equal(got, []string{"call-1|item-9|", "call-1", "item-9"}) {
		t.Errorf("the spellings of a bridge id are %q", got)
	}
	if got := callSpellings(" "); got != nil {
		t.Errorf("a blank id has the spellings %q", got)
	}
}

// Each call gets a uid once: the calls of one reply that repeat a provider id share one uid, a call without an id gets its own, and a uid a
// call has, or another call of the reply with the same id has, is kept
func TestCallsTakeTheirUIDsOnce(t *testing.T) {
	t.Parallel()
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1"}, {Id: " call-1|item-1 "}, {Id: "call-2"},
		{}, {}, {Id: "call-3", Uid: "kept"}, {Id: "call-3"}}}
	stampCalls(m)
	calls := m.GetToolCalls()
	var uids []string
	for _, call := range calls {
		if call.GetUid() == "" {
			t.Fatalf("the call %q has no uid", call.GetId())
		}
		uids = append(uids, call.GetUid())
	}
	if uids[0] != uids[1] || uids[0] == uids[2] {
		t.Errorf("the calls of one reply hold the uids %q, want call-1 twice under one uid and call-2 under another", uids[:3])
	}
	if uids[3] == uids[4] || uids[3] == uids[0] {
		t.Errorf("the calls without an id hold the uids %q and %q, want one each", uids[3], uids[4])
	}
	if uids[5] != "kept" || uids[6] != "kept" {
		t.Errorf("the calls of an id with a kept uid hold %q and %q", uids[5], uids[6])
	}
	stampCalls(m)
	for i, call := range m.GetToolCalls() {
		if call.GetUid() != uids[i] {
			t.Errorf("stamping again moved the uid of call %d from %q to %q", i, uids[i], call.GetUid())
		}
	}
}

// A result pairs with the newest call that names its id after the last user message, by any spelling of the id, also when the call came in
// the same append. A user message ends the calls a result can answer, and a result that has its call uid keeps it. The pairing is stored
func TestResultsPairWithTheNearestCall(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	first, firstResult := callMessage("call-1", "{}"), resultMessage("call-1", "one")
	again, againResult := callMessage("call-1", "{}"), resultMessage("call-1", "two")
	turn, late := plainMessage(sessionsv1.Role_ROLE_USER, "next"), resultMessage("call-1", "late")
	bridged, bridgedResult := callMessage("call-9|item-9", "{}"), resultMessage("item-9", "bridged")
	given := resultMessage("call-9", "given")
	given.ToolCallUid = "given-uid"
	for _, m := range []*sessionsv1.Message{plainMessage(sessionsv1.Role_ROLE_USER, "ask"), first, firstResult, again, againResult, turn, late, bridged,
		bridgedResult, given} {
		if err := st.Append(ctx, id, m); err != nil {
			t.Fatal(err)
		}
	}
	batch, batchCall, batchResult := plainMessage(sessionsv1.Role_ROLE_USER, "batch"), callMessage("call-5", "{}"), resultMessage("call-5", "five")
	if err := st.Append(ctx, id, batch, batchCall, batchResult); err != nil {
		t.Fatal(err)
	}
	want := map[*sessionsv1.Message]string{firstResult: first.GetToolCalls()[0].GetUid(), againResult: again.GetToolCalls()[0].GetUid(), late: "",
		bridgedResult: bridged.GetToolCalls()[0].GetUid(), given: "given-uid", batchResult: batchCall.GetToolCalls()[0].GetUid()}
	if firstResult.GetToolCallUid() == againResult.GetToolCallUid() {
		t.Error("two calls that repeat a provider id in two replies share a uid")
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	for m, uid := range want {
		if m.GetToolCallUid() != uid {
			t.Errorf("the result %q pairs with %q, want %q", m.GetText(), m.GetToolCallUid(), uid)
		}
		if read := messageWithUID(stored, m.GetUid()); read.GetToolCallUid() != uid {
			t.Errorf("the stored result %q pairs with %q, want %q", m.GetText(), read.GetToolCallUid(), uid)
		}
	}
	for _, call := range []*sessionsv1.Message{first, again, bridged, batchCall} {
		if read := messageWithUID(stored, call.GetUid()); read.GetToolCalls()[0].GetUid() != call.GetToolCalls()[0].GetUid() {
			t.Errorf("the stored call reads the uid %q, want %q", read.GetToolCalls()[0].GetUid(), call.GetToolCalls()[0].GetUid())
		}
	}
}

// A row that holds two occurrences of one provider id keeps the uid of each occurrence, in call order, and a later result of that id pairs
// with the last occurrence (upstream test_message_verbs_contract.py, a folded row keeps the uid of every occurrence, and test_message_uid.py
// test_a_fold_after_a_shared_uid_row_keeps_each_call_aligned_with_its_uid)
func TestAFoldedRowKeepsTheUIDOfEachOccurrence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	folded := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Uid: "uid-first"},
		{Id: "call-1", Name: "terminal", Uid: "uid-second"}}}
	if err := st.Append(ctx, id, folded); err != nil {
		t.Fatal(err)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != 1 {
		t.Fatalf("the session reads %d messages: %v", len(stored), err)
	}
	var uids []string
	for _, call := range stored[0].GetToolCalls() {
		uids = append(uids, call.GetUid())
	}
	if !slices.Equal(uids, []string{"uid-first", "uid-second"}) {
		t.Errorf("the folded row reads the call uids %q", uids)
	}
	result := resultMessage("call-1", "out")
	if err := st.Append(ctx, id, result); err != nil {
		t.Fatal(err)
	}
	if result.GetToolCallUid() != "uid-second" {
		t.Errorf("the result of the folded calls pairs with %q, want the last occurrence", result.GetToolCallUid())
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var column string
	if err := db.QueryRowContext(ctx, `SELECT tool_call_uids FROM messages WHERE id = ?`, folded.GetId()).Scan(&column); err != nil {
		t.Fatal(err)
	}
	if column != `["uid-first","uid-second"]` {
		t.Errorf("the tool_call_uids column holds %s", column)
	}
}

// What a message keeps besides its text is stored and read back: the observed flag, the once key, the admission, the refusal notice in the
// display metadata and the pairing. A message without them stores NULL in their columns
func TestIdentityColumnsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	full := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "seen in the group", Observed: true, Once: "completion:admission-1",
		Admission: "admission-1", Refused: "The model refused this message.", PlatformId: "p-1"}
	bare := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "plain")
	if err := st.Append(ctx, id, full, bare); err != nil {
		t.Fatal(err)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != 2 {
		t.Fatalf("the session reads %d messages: %v", len(stored), err)
	}
	read := stored[0]
	if !read.GetObserved() || read.GetOnce() != full.GetOnce() || read.GetAdmission() != full.GetAdmission() || read.GetRefused() != full.GetRefused() ||
		read.GetPlatformId() != "p-1" {
		t.Errorf("the stored message reads observed %v, once %q, admission %q, refused %q", read.GetObserved(), read.GetOnce(), read.GetAdmission(),
			read.GetRefused())
	}
	db, done, err := st.read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var metadata string
	if err := db.QueryRowContext(ctx, `SELECT display_metadata FROM messages WHERE id = ?`, full.GetId()).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	var shape struct {
		Refused struct {
			Notice string `json:"notice"`
		} `json:"content_refused"`
	}
	if err := json.Unmarshal([]byte(metadata), &shape); err != nil || shape.Refused.Notice != full.GetRefused() {
		t.Errorf("the display metadata holds %s (%v)", metadata, err)
	}
	var observed int
	var once, admission, notice, calls, call sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT observed, once_key, admission, display_metadata, tool_call_uids, tool_call_uid FROM messages WHERE id = ?`,
		bare.GetId()).Scan(&observed, &once, &admission, &notice, &calls, &call); err != nil {
		t.Fatal(err)
	}
	if observed != 0 || once.Valid || admission.Valid || notice.Valid || calls.Valid || call.Valid {
		t.Errorf("a plain message stores observed %d, once %v, admission %v, metadata %v, call uids %v and call uid %v", observed, once, admission,
			notice, calls, call)
	}
}

// The version of a stored message is the same on every read and the same that the append gave the message. An edit of a column the message
// owns moves it, and a change of its state, its display columns or a reaction to it does not
func TestRowVersionFollowsTheOwnedColumns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	m := callMessage("call-1", "{\"path\": \"bad \xff\xfe bytes\"}")
	m.Text, m.Reasoning, m.Tokens, m.FinishReason, m.Shown = "text with bad \xff bytes", "thinking", 12, "tool_calls", "what the user sees"
	if err := st.Append(ctx, id, m); err != nil {
		t.Fatal(err)
	}
	version := func() string {
		t.Helper()
		stored, err := st.Messages(ctx, id, sessions.All)
		if err != nil || len(stored) != 1 {
			t.Fatalf("the session reads %d messages: %v", len(stored), err)
		}
		return stored[0].GetVersion()
	}
	stamped := m.GetVersion()
	if stamped == "" || version() != stamped || version() != stamped {
		t.Fatalf("the append stamped the version %q and the reads give %q", stamped, version())
	}
	exec := func(statement string, args ...any) {
		t.Helper()
		if err := st.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, statement, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE messages SET display_kind = 'steer', display_metadata = '{"error_surface": {}}', api_content = 'sent', platform_message_id = 'p-9',
		active = 0, compacted = 1, model_only = 1, once_key = 'k', admission = 'a' WHERE id = ?`, m.GetId())
	exec(`INSERT INTO message_reactions (message_id, session_id, author, emoji, at) VALUES (?, ?, 'user', '+1', 1)`, m.GetId(), id)
	if got := version(); got != stamped {
		t.Errorf("a change of state and display moved the version from %q to %q", stamped, got)
	}
	exec(`UPDATE messages SET content = 'edited' WHERE id = ?`, m.GetId())
	edited := version()
	if edited == stamped {
		t.Error("an edit of the text left the version as it was")
	}
	exec(`UPDATE messages SET tool_call_uids = '["other"]' WHERE id = ?`, m.GetId())
	if got := version(); got == edited {
		t.Error("another call uid left the version as it was")
	}
	if rowVersion(&sessionsv1.Message{Text: "a"}) == rowVersion(&sessionsv1.Message{Text: "b"}) {
		t.Error("two texts have one version")
	}
	if rowVersion(&sessionsv1.Message{ToolCallId: "ab", ToolName: "c"}) == rowVersion(&sessionsv1.Message{ToolCallId: "a", ToolName: "bc"}) {
		t.Error("the version reads two values as one")
	}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "call-1", ToolName: "terminal"}
	unknown := proto.CloneOf(result)
	unknown.EffectDisposition = "unknown"
	if rowVersion(result) == rowVersion(unknown) {
		t.Error("two results that differ in their effect disposition alone have one version")
	}
	before := version()
	exec(`UPDATE messages SET effect_disposition = 'unknown' WHERE id = ?`, m.GetId())
	if got := version(); got == before {
		t.Error("another effect disposition left the version as it was")
	}
}

// identityExec runs one statement in a write of the store
func identityExec(t *testing.T, st *store, statement string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// identityColumn reads one text column of a stored row, NULL as not valid
func identityColumn(t *testing.T, st *store, column string, row int64) sql.NullString {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var value sql.NullString
	if err := db.QueryRowContext(t.Context(), `SELECT `+column+` FROM messages WHERE id = ?`, row).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

// Append gives every message it stores its id, its stored time and its version, keeps the uid and the time a message carries, mints a uid
// for a message without one, so two messages with one text and one time get two uids, gives each tool call a uid and its result the uid
// of its call, and puts the id and version of the stored row in place of those a message carried from another row. The tool_calls column
// keeps the calls in the shape providers send them, without their uids (upstream test_live_message_codec_contract.py
// test_replace_preserving_the_archive_stamps_every_row and the fresh rows of test_append_batch_stamps_fresh_and_row_addressed_rows,
// test_message_uid.py test_insert_mints_a_uid_and_stamps_the_callers_dict, test_uid_is_per_occurrence_not_derived_from_content_or_time and
// test_tool_call_uids_are_minted_on_the_assistant_and_paired_onto_the_results)
func TestAppendStampsEveryMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	at := timestamppb.New(time.Unix(1_700_000_000, 500_000_000))
	ask := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok", Time: at}
	twin := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "ok", Time: at}
	call := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: "{}"},
		{Id: "call-2", Name: "terminal", Arguments: "{}"}}}
	result := resultMessage("call-1", "out")
	given := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "u2", Uid: "uid-given", Id: 999, Version: "version-given"}
	list := []*sessionsv1.Message{ask, twin, call, result, given}
	started := time.Now()
	if err := st.Append(ctx, id, list...); err != nil {
		t.Fatal(err)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != len(list) {
		t.Fatalf("the session reads %d messages: %v", len(stored), err)
	}
	uids := map[string]bool{}
	for i, m := range list {
		read := stored[i]
		if m.GetId() != read.GetId() || m.GetUid() != read.GetUid() || m.GetVersion() == "" || m.GetVersion() != read.GetVersion() ||
			!proto.Equal(m.GetTime(), read.GetTime()) {
			t.Errorf("the message %q holds id %d, uid %q, version %q and time %v, the row %d, %q, %q and %v", m.GetText(), m.GetId(), m.GetUid(),
				m.GetVersion(), m.GetTime(), read.GetId(), read.GetUid(), read.GetVersion(), read.GetTime())
		}
		uids[m.GetUid()] = true
	}
	if len(uids) != len(list) || ask.GetUid() == twin.GetUid() {
		t.Errorf("the messages hold %d uids, want one each", len(uids))
	}
	if given.GetUid() != "uid-given" || given.GetId() == 999 || given.GetVersion() == "version-given" {
		t.Errorf("the given message holds uid %q, id %d and version %q after the append", given.GetUid(), given.GetId(), given.GetVersion())
	}
	if !ask.GetTime().AsTime().Equal(at.AsTime()) || given.GetTime().AsTime().Before(started.Add(-time.Second)) {
		t.Errorf("the messages hold the times %v and %v, want the given time and the time of the append", ask.GetTime(), given.GetTime())
	}
	first, second := call.GetToolCalls()[0].GetUid(), call.GetToolCalls()[1].GetUid()
	if first == "" || second == "" || first == second || result.GetToolCallUid() != first || stored[3].GetToolCallUid() != first {
		t.Errorf("the calls hold the uids %q and %q, and the result pairs with %q", first, second, result.GetToolCallUid())
	}
	column := identityColumn(t, st, "tool_calls", call.GetId()).String
	if strings.Contains(column, first) || !strings.Contains(column, `"id":"call-1"`) {
		t.Errorf("the tool_calls column holds %s", column)
	}
}

// An append to a session that a summary closed is refused before it stores anything while a live summary lock holds the session or a
// continuation follows it, with the *fault.CompressionClosed that names the tip to write to: the session itself under the lock, the
// continuation after it. Every message of a refused append keeps what it carried: its id, time, uid and version, and the uid of each of
// its calls (upstream test_live_message_codec_contract.py test_a_refused_write_only_drops_the_canonical_row). A session a summary closed
// that no live lock holds and nothing continues is an orphan, which the append reopens and stores to (upstream
// reopen_orphaned_compression_session)
func TestARefusedAppendLeavesTheMessagesAsGiven(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	given := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "u1", Time: timestamppb.New(time.Unix(100, 0))},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal"}, {Id: "call-2", Uid: "kept"}}},
		resultMessage("call-1", "out"),
		{Role: sessionsv1.Role_ROLE_USER, Text: "u2", Uid: "uid-given", Id: 999, Version: "version-given"},
	}
	fresh := func() []*sessionsv1.Message {
		list := make([]*sessionsv1.Message, len(given))
		for i, m := range given {
			list[i] = proto.Clone(m).(*sessionsv1.Message)
		}
		return list
	}
	// ended reads the end reason of a session, empty while it is open
	ended := func(session string) string {
		t.Helper()
		db, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		var reason string
		if err := db.QueryRowContext(ctx, `SELECT COALESCE(end_reason, '') FROM sessions WHERE id = ?`, session).Scan(&reason); err != nil {
			t.Fatal(err)
		}
		return reason
	}
	// refused appends the given messages, wants the refusal that names the tip, and wants the session closed with its stored messages as
	// they were
	refused := func(why, tip string, kept int) {
		t.Helper()
		list := fresh()
		var closed *fault.CompressionClosed
		if err := st.Append(ctx, id, list...); !errors.As(err, &closed) || closed.Session != id || closed.Tip != tip {
			t.Fatalf("an append to a session that a summary closed and %s answered %v, want the refusal that names the tip %s", why, err, tip)
		}
		for i, m := range list {
			if !proto.Equal(m, given[i]) {
				t.Errorf("the append refused because %s left %v on the message given as %v", why, m, given[i])
			}
		}
		if stored, err := st.Messages(ctx, id, sessions.All); err != nil || len(stored) != kept {
			t.Errorf("after the append refused because %s the session holds %d messages (%v), want %d", why, len(stored), err, kept)
		}
		if reason := ended(id); reason != sessions.EndCompression {
			t.Errorf("the append refused because %s left the session ended as %q", why, reason)
		}
	}
	closeIt := func() {
		t.Helper()
		identityExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	}
	closeIt()
	identityExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, 9e9)`, id, st.self()+":turn")
	refused("a live summary lock holds it", id, 0)
	// Once the lock expired nothing holds the session closed, so the append reopens it, deletes the lock and stores every message
	identityExec(t, st, `UPDATE compression_locks SET expires_at = 2 WHERE session_id = ?`, id)
	if err := st.Append(ctx, id, fresh()...); err != nil {
		t.Fatalf("an append to a session that a summary closed and nothing holds or continues answered %v", err)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != len(given) {
		t.Fatalf("the append to the reopened session stored %d messages (%v), want %d", len(stored), err, len(given))
	}
	if reason := ended(id); reason != "" {
		t.Errorf("the append to an orphan left the session ended as %q", reason)
	}
	if locks := readCount(t, st, `SELECT COUNT(*) FROM compression_locks WHERE session_id = ?`, id); locks != 0 {
		t.Errorf("the append to an orphan left %d summary locks on it", locks)
	}
	closeIt()
	identityExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES ('next', 'default',
		'app', ?, ?, ?, 1)`, sessions.RelationContinuation, id, id)
	refused("a continuation follows it", "next", len(given))
	if onward, err := st.Messages(ctx, "next", sessions.All); err != nil || len(onward) != 0 {
		t.Errorf("the refused append stored %d messages in the continuation (%v)", len(onward), err)
	}
}

// The uids that a merged message absorbed are stored and read as the uids that are not empty, each once and in their order, and a message
// that absorbed none stores NULL. A list another writer stored reads as its entries that are text, and a list that is no JSON as none
// (upstream identity.py _uid_list and _absorbed_uids_json, test_message_uid.py
// test_flushed_survivor_persists_the_absorbed_uids_and_restore_returns_them)
func TestAbsorbedUIDsAreUniqueAndNonEmpty(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	merged := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "first\n\nsecond", Absorbed: []string{"b", "", "a", "b"}}
	alone := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "alone", Absorbed: []string{""}}
	if err := st.Append(ctx, id, merged, alone); err != nil {
		t.Fatal(err)
	}
	if column := identityColumn(t, st, "absorbed_message_uids", merged.GetId()); column.String != `["b","a"]` {
		t.Errorf("the merged message stores the absorbed uids %v", column)
	}
	if column := identityColumn(t, st, "absorbed_message_uids", alone.GetId()); column.Valid {
		t.Errorf("a message that absorbed no uid stores %q, want NULL", column.String)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != 2 {
		t.Fatalf("the session reads %d messages: %v", len(stored), err)
	}
	if !slices.Equal(stored[0].GetAbsorbed(), []string{"b", "a"}) || stored[1].GetAbsorbed() != nil {
		t.Errorf("the messages read the absorbed uids %q and %q", stored[0].GetAbsorbed(), stored[1].GetAbsorbed())
	}
	if stored[0].GetVersion() != merged.GetVersion() || rowVersion(stored[0]) != merged.GetVersion() {
		t.Errorf("the merged message has the versions %q, %q and %q", merged.GetVersion(), stored[0].GetVersion(), rowVersion(stored[0]))
	}
	for text, want := range map[string][]string{`["x", 7, "", "x", "y", null]`: {"x", "y"}, `not json`: nil, `{"x": "y"}`: nil, `"x"`: nil} {
		identityExec(t, st, `UPDATE messages SET absorbed_message_uids = ? WHERE id = ?`, text, alone.GetId())
		read, err := st.Messages(ctx, id, sessions.All)
		if err != nil {
			t.Fatal(err)
		}
		if got := read[1].GetAbsorbed(); !slices.Equal(got, want) {
			t.Errorf("the stored list %s reads as the absorbed uids %q, want %q", text, got, want)
		}
	}
}

// The uid of each tool call is read from the entry at its place: an entry that is no text gives its call no uid and leaves the other calls
// theirs, and a column that holds no JSON array gives no call a uid (upstream identity.py _uid_map, which drops an entry that names no uid
// and keeps the rest)
func TestCallUIDsAreReadPlaceByPlace(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		text string
		want []string
	}{
		{`["u1", 7, "u3"]`, []string{"u1", "", "u3"}},
		{`["u1"]`, []string{"u1", "", ""}},
		{`["u1", "u2", "u3", "u4"]`, []string{"u1", "u2", "u3"}},
		{`{"a": "u1"}`, []string{"", "", ""}},
		{`not json`, []string{"", "", ""}},
		{``, []string{"", "", ""}},
	} {
		calls := []*sessionsv1.ToolCall{{Id: "a"}, {Id: "b"}, {Id: "c"}}
		var got []string
		for _, call := range withCallUIDs(calls, c.text) {
			got = append(got, call.GetUid())
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("the column %s gives the calls the uids %q, want %q", c.text, got, c.want)
		}
	}
}

// A result pairs with the nearest call that names its id also when that call carries no uid, as a row another writer stored does, and then
// it pairs with nothing rather than with an older call that gave the same id (upstream test_message_uid.py
// test_a_reused_provider_id_pairs_with_the_nearest_call_only)
func TestAResultOfACallWithoutAUIDPairsWithNothing(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	older, olderResult := callMessage("call-x", "{}"), resultMessage("call-x", "r1")
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "q1"), older, olderResult, plainMessage(sessionsv1.Role_ROLE_USER, "q2")); err != nil {
		t.Fatal(err)
	}
	calls, err := encodeCalls(older.GetToolCalls())
	if err != nil {
		t.Fatal(err)
	}
	identityExec(t, st, `INSERT INTO messages (session_id, role, content, tool_calls, timestamp, message_uid) VALUES (?, 'assistant', '', ?, 5,
		'outside-call')`, id, calls)
	late := resultMessage("call-x", "r2")
	if err := st.Append(ctx, id, late); err != nil {
		t.Fatal(err)
	}
	if olderResult.GetToolCallUid() != older.GetToolCalls()[0].GetUid() || late.GetToolCallUid() != "" {
		t.Errorf("the results pair with %q and %q, want the first call's uid and none", olderResult.GetToolCallUid(), late.GetToolCallUid())
	}
	if column := identityColumn(t, st, "tool_call_uid", late.GetId()); column.Valid {
		t.Errorf("the late result stores the call uid %q, want NULL", column.String)
	}
}

// The uid of every message and of every tool call survives every copy: an in-place compaction's copies for the model, with the uid a
// summary was given kept as given, a continuation's copies and an export read back into another store, and each copied result pairs with
// its copied call. The uids a merged message absorbed survive with it (upstream test_message_uid.py
// test_tool_call_uids_survive_compaction_copies_rotation_and_import, test_in_place_compaction_keeps_uids_on_the_new_generation_and_the_tail_clone
// and test_compaction_copy_and_export_import_keep_the_witness)
func TestCallUIDsSurviveEveryCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	call, result := callMessage("call-1", "{}"), resultMessage("call-1", "r")
	composite := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q\n\nr", Absorbed: []string{"absorbed-uid"}}
	order := []*sessionsv1.Message{composite, call, result, plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "done")}
	if err := st.Append(ctx, id, order...); err != nil {
		t.Fatal(err)
	}
	uid := call.GetToolCalls()[0].GetUid()
	check := func(step string, list []*sessionsv1.Message, summary string) {
		t.Helper()
		want := []string{summary}
		for _, m := range order {
			want = append(want, m.GetUid())
		}
		if got := messageUIDList(list); !slices.Equal(got, want) {
			t.Fatalf("after %s the model reads the uids %q, want %q", step, got, want)
		}
		if calls := list[2].GetToolCalls(); len(calls) != 1 || calls[0].GetUid() != uid || list[3].GetToolCallUid() != uid {
			t.Errorf("after %s the calls are %v and the result pairs with %q, want the call and its result under %q", step, calls,
				list[3].GetToolCallUid(), uid)
		}
		if absorbed := list[1].GetAbsorbed(); !slices.Equal(absorbed, []string{"absorbed-uid"}) {
			t.Errorf("after %s the merged message absorbed %q", step, absorbed)
		}
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	compacted := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "summary", Summary: true, ModelOnly: true, Uid: "engine-uid"}}
	for _, m := range model {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id, copied.ModelOnly = 0, true
		compacted = append(compacted, copied)
	}
	if err := st.Compact(ctx, id, model[len(model)-1].GetId(), revisionOf(t, st, id), compacted, nil, nil); err != nil {
		t.Fatal(err)
	}
	if model, err = st.Messages(ctx, id, sessions.Model); err != nil {
		t.Fatal(err)
	}
	check("the compaction", model, "engine-uid")
	carried := make([]*sessionsv1.Message, len(model))
	for i, m := range model {
		carried[i] = proto.Clone(m).(*sessionsv1.Message)
		carried[i].Id = 0
	}
	child, err := st.Continue(ctx, id, revisionOf(t, st, id), &sessionsv1.Session{}, carried)
	if err != nil {
		t.Fatal(err)
	}
	childModel, err := st.Messages(ctx, child.GetId(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	check("the continuation", childModel, "engine-uid")
	transcripts, err := st.Export(ctx, &sessionsv1.ExportRequest{Filter: &sessionsv1.Filter{Ids: []string{child.GetId()}}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := export.JSONL(transcripts)
	if err != nil {
		t.Fatal(err)
	}
	restored := restoredBackup(t, data)
	other, _ := openTestStore(t, t.TempDir())
	if _, err := other.Import(ctx, "default", restored); err != nil {
		t.Fatal(err)
	}
	imported, err := other.Messages(ctx, child.GetId(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	check("the import", imported, "engine-uid")
}

// Of the calls of one row that name a result's id, the last that has a uid answers, a later call of the row without a uid leaves an earlier
// call's uid, and a row whose calls name the id only without a uid answers with none, which stops the search (upstream turns.py
// index_tool_call_uids, which takes every spelling a row names out of the index and then indexes only the calls that have a uid)
func TestAnsweringCallTakesTheLastCallWithAUID(t *testing.T) {
	t.Parallel()
	calls := func(pairs ...string) []*sessionsv1.ToolCall {
		var out []*sessionsv1.ToolCall
		for i := 0; i+1 < len(pairs); i += 2 {
			out = append(out, &sessionsv1.ToolCall{Id: pairs[i], Uid: pairs[i+1]})
		}
		return out
	}
	for _, c := range []struct {
		label  string
		calls  []*sessionsv1.ToolCall
		wanted string
		uid    string
		named  bool
	}{
		{"two calls with uids", calls("x", "u1", "x", "u2"), "x", "u2", true},
		{"a later call without a uid", calls("x", "u1", "x", ""), "x", "u1", true},
		{"a bridge id and a later call of one of its parts", calls("x|y", "u1", "y", "u2"), "y", "u2", true},
		{"a result that names the bridge id", calls("x|y", "u1", "z", "u2"), "x|y", "u1", true},
		{"calls without uids", calls("x", "", "x", ""), "x", "", true},
		{"no call of the id", calls("y", "u1"), "x", "", false},
	} {
		if uid, named := answeringCall(c.calls, callSpellings(c.wanted)); uid != c.uid || named != c.named {
			t.Errorf("%s answer %q, named %v, want %q, %v", c.label, uid, named, c.uid, c.named)
		}
	}
}

// A message takes the identity of the stored row that holds it where the row has one: the row's uid and call uid win, each call takes the
// uid of the same occurrence of its provider id in the row, an occurrence the row lacks keeps the message's uid so a later call a fold
// added stays paired, and a call the row holds without a uid, a call the row never made and a call without an id keep the message's. A row
// without a uid or a call uid leaves the message's (upstream identity.py _restore_row_identity and _live_extends)
func TestRestoreRowIdentityLetsTheStoredIdentityWin(t *testing.T) {
	t.Parallel()
	row := &sessionsv1.Message{Uid: "row", ToolCallUid: "row-call", ToolCalls: []*sessionsv1.ToolCall{{Id: "X", Uid: "r1"}, {Id: "X|item", Uid: "r2"},
		{Id: "Y"}, {Id: "W", Uid: "r4"}}}
	m := &sessionsv1.Message{Uid: "mine", ToolCallUid: "mine-call", ToolCalls: []*sessionsv1.ToolCall{{Id: "X", Uid: "m1"}, {Id: "X"},
		{Id: "X", Uid: "m3"}, {Id: "Y", Uid: "m4"}, {Id: "Z", Uid: "m5"}, {Uid: "m6"}}}
	restoreRowIdentity(m, row)
	if m.GetUid() != "row" || m.GetToolCallUid() != "row-call" {
		t.Errorf("the message holds the uid %q and the call uid %q, want the row's", m.GetUid(), m.GetToolCallUid())
	}
	if got := callUIDList(m.GetToolCalls()); !slices.Equal(got, []string{"r1", "r2", "m3", "m4", "m5", "m6"}) {
		t.Errorf("the calls hold the uids %q", got)
	}
	bare := &sessionsv1.Message{Uid: "mine", ToolCallUid: "mine-call"}
	restoreRowIdentity(bare, &sessionsv1.Message{})
	if bare.GetUid() != "mine" || bare.GetToolCallUid() != "mine-call" {
		t.Errorf("a row without uids left the uid %q and the call uid %q", bare.GetUid(), bare.GetToolCallUid())
	}
}

// A result pairs with the newest call that named its id, past a nearer reply that never named it, and the results of one reply that repeats
// a provider id all carry the one uid its calls share, the message and its row alike (upstream test_message_uid.py
// test_a_result_pairs_with_the_assistant_that_named_it_not_the_nearest_one and
// test_one_response_repeating_a_provider_id_shares_one_uid_its_results_all_carry)
func TestResultsPairWithTheCallThatNamedThem(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	one, two := callMessage("call_1", "{}"), callMessage("call_2", "{}")
	second, first := resultMessage("call_2", "r2"), resultMessage("call_1", "r1")
	repeated := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call_x", Name: "terminal", Arguments: "{}"},
		{Id: "call_x", Name: "terminal", Arguments: "{}"}}}
	a, b := resultMessage("call_x", "a"), resultMessage("call_x", "b")
	if err := st.Append(ctx, id, plainMessage(sessionsv1.Role_ROLE_USER, "q"), one, two, second, first, plainMessage(sessionsv1.Role_ROLE_USER, "again"),
		repeated, a, b); err != nil {
		t.Fatal(err)
	}
	shared := repeated.GetToolCalls()[0].GetUid()
	if shared == "" || repeated.GetToolCalls()[1].GetUid() != shared {
		t.Fatalf("the calls of one reply hold the uids %q", callUIDList(repeated.GetToolCalls()))
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		result *sessionsv1.Message
		uid    string
	}{{second, two.GetToolCalls()[0].GetUid()}, {first, one.GetToolCalls()[0].GetUid()}, {a, shared}, {b, shared}} {
		row := messageWithUID(stored, c.result.GetUid())
		if c.uid == "" || c.result.GetToolCallUid() != c.uid || row.GetToolCallUid() != c.uid {
			t.Errorf("the result %q pairs with %q and its row with %q, want %q", c.result.GetText(), c.result.GetToolCallUid(), row.GetToolCallUid(),
				c.uid)
		}
	}
}

// A message that names its stored row by id rewrites that row and never the row's identity. The row keeps its uid, which the message takes
// whatever uid it carried or lacked; a merged message stores the uids it absorbed; a call that lost its uid takes the row's, a call the
// message dropped leaves no uid behind, and the session counts the calls left. A message without a version that names a reply another
// writer filled writes nothing, takes the row's uid for each occurrence the row holds and keeps its own for a later occurrence a fold
// added (upstream test_message_uid.py test_row_addressed_rewrite_keeps_the_uid, test_rewrite_adopts_the_stored_uid_onto_a_dict_that_lacks_one,
// test_flushed_survivor_persists_the_absorbed_uids_and_restore_returns_them, test_a_row_rewrite_keeps_the_tool_call_uids,
// test_a_rewrite_that_drops_a_call_does_not_write_its_uid_back, test_a_rewrite_keeps_a_fold_that_extends_a_stored_occurrence_list and
// test_a_rewrite_keeps_a_folds_per_occurrence_list_over_the_stored_single_uid; identity.py _fill_missing_tool_call_uids,
// _restore_row_identity and _live_extends)
func TestARowAddressedRewriteKeepsTheRowIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	calls := func(id string, uids ...string) []*sessionsv1.ToolCall {
		out := make([]*sessionsv1.ToolCall, len(uids))
		for i, uid := range uids {
			out[i] = &sessionsv1.ToolCall{Id: id, Name: "terminal", Arguments: "{}", Uid: uid}
		}
		return out
	}
	assistant := sessionsv1.Role_ROLE_ASSISTANT
	st, id := pruneOwned(t, plainMessage(sessionsv1.Role_ROLE_USER, "first, never answered"), plainMessage(sessionsv1.Role_ROLE_USER, "second"),
		&sessionsv1.Message{Role: assistant, Text: "x", ToolCalls: append(calls("c1", ""), calls("c2", "")...)},
		&sessionsv1.Message{Role: assistant, Text: "a", ToolCalls: calls("X", "u1", "u2")},
		&sessionsv1.Message{Role: assistant, Text: "b", ToolCalls: calls("X", "u3")},
		&sessionsv1.Message{Role: assistant, Text: "c", ToolCalls: calls("Y", "v1")},
		&sessionsv1.Message{Role: assistant, Text: "d", ToolCalls: calls("Y", "v2")})
	read := pruneRows(t, st, id, sessions.Model)
	rows := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id)
	batch := func(step string, m *sessionsv1.Message, want sessions.Disposition) sessions.Outcome {
		t.Helper()
		outcomes, err := st.AppendBatch(ctx, id, 0, []*sessionsv1.Message{m})
		if err != nil || len(outcomes) != 1 || outcomes[0].Disposition != want || outcomes[0].ID != m.GetId() {
			t.Fatalf("%s answered %v (%v)", step, outcomes, err)
		}
		return outcomes[0]
	}

	edited := proto.CloneOf(read[0])
	edited.Uid, edited.Text = "other-uid", "first (edited)"
	batch("the edit that carries another uid", edited, sessions.BatchRepaired)
	prompt := pruneRows(t, st, id, sessions.Model)[0]
	if edited.GetUid() != read[0].GetUid() || prompt.GetUid() != read[0].GetUid() || prompt.GetText() != "first (edited)" {
		t.Errorf("the edit holds the uid %q and the row the uid %q and the text %q, want the uid %q", edited.GetUid(), prompt.GetUid(),
			prompt.GetText(), read[0].GetUid())
	}
	survivor := proto.CloneOf(prompt)
	survivor.Uid, survivor.Text, survivor.Absorbed = "", "first, never answered\n\nsecond", []string{read[1].GetUid()}
	batch("the merged message without a uid", survivor, sessions.BatchRepaired)
	if survivor.GetUid() != read[0].GetUid() {
		t.Errorf("the merged message took the uid %q, want the row's %q", survivor.GetUid(), read[0].GetUid())
	}
	if column := identityColumn(t, st, "absorbed_message_uids", read[0].GetId()); column.String != `["`+read[1].GetUid()+`"]` {
		t.Errorf("the merged row stores the absorbed uids %v", column)
	}
	if column := identityColumn(t, st, "absorbed_message_uids", read[1].GetId()); column.Valid {
		t.Errorf("the absorbed row stores the absorbed uids %q, want NULL", column.String)
	}
	if model := pruneRows(t, st, id, sessions.Model); !slices.Equal(model[0].GetAbsorbed(), []string{read[1].GetUid()}) || model[1].GetAbsorbed() != nil {
		t.Errorf("the rows read the absorbed uids %q and %q", model[0].GetAbsorbed(), model[1].GetAbsorbed())
	}

	kept := read[2].GetToolCalls()[0].GetUid()
	reply := proto.CloneOf(read[2])
	reply.ToolCalls = calls("c1", "")
	batch("the reply that lost a uid and dropped a call", reply, sessions.BatchRepaired)
	if column := identityColumn(t, st, "tool_call_uids", read[2].GetId()); kept == "" || column.String != `["`+kept+`"]` ||
		reply.GetToolCalls()[0].GetUid() != kept {
		t.Errorf("the reply stores the call uids %v and holds %q, want the kept uid %q alone", column, reply.GetToolCalls()[0].GetUid(), kept)
	}
	if n := readCount(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, id); n != 6 {
		t.Errorf("the session counts %d tool calls, want 6", n)
	}

	for _, c := range []struct {
		step string
		row  *sessionsv1.Message
		text string
		fold []*sessionsv1.ToolCall
		want []string
	}{
		{"a fold that extends the stored occurrences", read[3], "a", calls("X", "u1", "u2", "u3"), []string{"u1", "u2", "u3"}},
		{"a fold whose stored occurrences carry other uids or none", read[3], "a", calls("X", "", "w2", "u3"), []string{"u1", "u2", "u3"}},
		{"a fold over a stored single uid", read[5], "c", calls("Y", "v1", "v2"), []string{"v1", "v2"}},
	} {
		fold := &sessionsv1.Message{Id: c.row.GetId(), Role: assistant, Text: c.text + "\n\nmore", ToolCalls: c.fold}
		if got := batch(c.step, fold, sessions.BatchAdopted); got.Canonical.GetText() != c.text {
			t.Errorf("%s was lent the text %q, want %q", c.step, got.Canonical.GetText(), c.text)
		}
		if got := callUIDList(fold.GetToolCalls()); !slices.Equal(got, c.want) || fold.GetUid() != c.row.GetUid() {
			t.Errorf("%s holds the uid %q and the call uids %q, want %q and %q", c.step, fold.GetUid(), got, c.row.GetUid(), c.want)
		}
		if stored := messageWithUID(pruneRows(t, st, id, sessions.Model), c.row.GetUid()); stored.GetText() != c.text ||
			!slices.Equal(callUIDList(stored.GetToolCalls()), callUIDList(c.row.GetToolCalls())) {
			t.Errorf("%s left the row %q with the call uids %q", c.step, stored.GetText(), callUIDList(stored.GetToolCalls()))
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id); n != rows {
		t.Errorf("the rewrites left %d rows, want %d", n, rows)
	}
}
