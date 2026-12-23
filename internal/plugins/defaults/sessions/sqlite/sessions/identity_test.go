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

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/export"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verifies callID extraction and callSpellings splitting across pipe-delimited bridge IDs.
func TestCallSpellings(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ id, pairs string }{{" call-1|item-9 ", "call-1"}, {"call-1", "call-1"}, {"|item-9", "|item-9"}, {"  ", ""}} {
		if got := callID(c.id); got != c.pairs {
			t.Errorf("callID(%q) = %q, want %q", c.id, got, c.pairs)
		}
	}
	if got := callSpellings(" call-1|item-9| "); !slices.Equal(got, []string{"call-1|item-9|", "call-1", "item-9"}) {
		t.Errorf("bridge ID spellings = %q", got)
	}
	if got := callSpellings(" "); got != nil {
		t.Errorf("blank ID spellings = %q, want nil", got)
	}
}

// Verifies that stampCalls assigns UIDs once, shares UIDs across repeated provider IDs, and preserves existing UIDs.
func TestCallsTakeTheirUIDsOnce(t *testing.T) {
	t.Parallel()
	m := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1"}, {Id: " call-1|item-1 "}, {Id: "call-2"},
		{}, {}, {Id: "call-3", Uid: "kept"}, {Id: "call-3"}}}
	stampCalls(m)
	calls := m.GetToolCalls()
	var uids []string
	for _, call := range calls {
		if call.GetUid() == "" {
			t.Fatalf("call %q has empty UID", call.GetId())
		}
		uids = append(uids, call.GetUid())
	}
	if uids[0] != uids[1] || uids[0] == uids[2] {
		t.Errorf("call UIDs = %q, want shared UID for call-1 and distinct UID for call-2", uids[:3])
	}
	if uids[3] == uids[4] || uids[3] == uids[0] {
		t.Errorf("anonymous call UIDs = %q and %q, want distinct UIDs", uids[3], uids[4])
	}
	if uids[5] != "kept" || uids[6] != "kept" {
		t.Errorf("preserved call UIDs = %q and %q, want kept", uids[5], uids[6])
	}
	stampCalls(m)
	for i, call := range m.GetToolCalls() {
		if call.GetUid() != uids[i] {
			t.Errorf("second stampCalls changed call %d UID from %q to %q", i, uids[i], call.GetUid())
		}
	}
}

// Verifies that tool results pair with the most recent matching call after the last user turn and respect explicit ToolCallUid.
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
		t.Error("distinct replies with repeated provider ID shared a call UID")
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	for m, uid := range want {
		if m.GetToolCallUid() != uid {
			t.Errorf("result %q paired with %q, want %q", m.GetText(), m.GetToolCallUid(), uid)
		}
		if read := messageWithUID(stored, m.GetUid()); read.GetToolCallUid() != uid {
			t.Errorf("stored result %q paired with %q, want %q", m.GetText(), read.GetToolCallUid(), uid)
		}
	}
	for _, call := range []*sessionsv1.Message{first, again, bridged, batchCall} {
		if read := messageWithUID(stored, call.GetUid()); read.GetToolCalls()[0].GetUid() != call.GetToolCalls()[0].GetUid() {
			t.Errorf("stored call UID = %q, want %q", read.GetToolCalls()[0].GetUid(), call.GetToolCalls()[0].GetUid())
		}
	}
}

// Verifies that folded rows preserve per-occurrence call UIDs in order and pair subsequent results with the last occurrence.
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
		t.Fatalf("read %d messages (%v), want 1", len(stored), err)
	}
	var uids []string
	for _, call := range stored[0].GetToolCalls() {
		uids = append(uids, call.GetUid())
	}
	if !slices.Equal(uids, []string{"uid-first", "uid-second"}) {
		t.Errorf("folded row call UIDs = %q, want [uid-first uid-second]", uids)
	}
	result := resultMessage("call-1", "out")
	if err := st.Append(ctx, id, result); err != nil {
		t.Fatal(err)
	}
	if result.GetToolCallUid() != "uid-second" {
		t.Errorf("result paired with %q, want uid-second", result.GetToolCallUid())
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
		t.Errorf("tool_call_uids = %s", column)
	}
}

// Verifies round-tripping of observed, once_key, admission, content_refused display metadata, and NULL defaults.
func TestIdentityColumnsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	full := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "seen in group", Observed: true, Once: "completion:admission-1",
		Admission: "admission-1", Refused: "The model refused this message.", PlatformId: "p-1"}
	bare := plainMessage(sessionsv1.Role_ROLE_ASSISTANT, "plain")
	if err := st.Append(ctx, id, full, bare); err != nil {
		t.Fatal(err)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != 2 {
		t.Fatalf("read %d messages (%v), want 2", len(stored), err)
	}
	read := stored[0]
	if !read.GetObserved() || read.GetOnce() != full.GetOnce() || read.GetAdmission() != full.GetAdmission() || read.GetRefused() != full.GetRefused() ||
		read.GetPlatformId() != "p-1" {
		t.Errorf("stored message metadata mismatch: observed=%v once=%q admission=%q refused=%q", read.GetObserved(), read.GetOnce(),
			read.GetAdmission(), read.GetRefused())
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
		t.Errorf("display_metadata = %s (%v)", metadata, err)
	}
	var observed int
	var once, admission, notice, calls, call sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT observed, once_key, admission, display_metadata, tool_call_uids, tool_call_uid FROM messages WHERE id = ?`,
		bare.GetId()).Scan(&observed, &once, &admission, &notice, &calls, &call); err != nil {
		t.Fatal(err)
	}
	if observed != 0 || once.Valid || admission.Valid || notice.Valid || calls.Valid || call.Valid {
		t.Errorf("plain message non-null identity columns: observed=%d once=%v admission=%v metadata=%v calls=%v call=%v", observed, once,
			admission, notice, calls, call)
	}
}

// Verifies that rowVersion changes only on content-owned column edits and remains invariant across display, state, and reaction changes.
func TestRowVersionFollowsTheOwnedColumns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := ownedTestSession(t, st)
	m := callMessage("call-1", "{\"path\": \"bad \xff\xfe bytes\"}")
	m.Text, m.Reasoning, m.Tokens, m.FinishReason, m.Shown = "text with bad \xff bytes", "thinking", 12, "tool_calls", "displayed text"
	if err := st.Append(ctx, id, m); err != nil {
		t.Fatal(err)
	}
	version := func() string {
		t.Helper()
		stored, err := st.Messages(ctx, id, sessions.All)
		if err != nil || len(stored) != 1 {
			t.Fatalf("read %d messages (%v), want 1", len(stored), err)
		}
		return stored[0].GetVersion()
	}
	stamped := m.GetVersion()
	if stamped == "" || version() != stamped || version() != stamped {
		t.Fatalf("append version = %q, read version = %q", stamped, version())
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
		t.Errorf("display/state/reaction updates changed version from %q to %q", stamped, got)
	}
	exec(`UPDATE messages SET content = 'edited' WHERE id = ?`, m.GetId())
	edited := version()
	if edited == stamped {
		t.Error("content edit did not change version")
	}
	exec(`UPDATE messages SET tool_call_uids = '["other"]' WHERE id = ?`, m.GetId())
	if got := version(); got == edited {
		t.Error("tool_call_uids edit did not change version")
	}
	if rowVersion(&sessionsv1.Message{Text: "a"}) == rowVersion(&sessionsv1.Message{Text: "b"}) {
		t.Error("distinct texts produced identical rowVersion")
	}
	if rowVersion(&sessionsv1.Message{ToolCallId: "ab", ToolName: "c"}) == rowVersion(&sessionsv1.Message{ToolCallId: "a", ToolName: "bc"}) {
		t.Error("rowVersion collided across field boundary")
	}
	result := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_TOOL, Text: "out", ToolCallId: "call-1", ToolName: "terminal"}
	unknown := proto.CloneOf(result)
	unknown.EffectDisposition = "unknown"
	if rowVersion(result) == rowVersion(unknown) {
		t.Error("distinct effect_disposition produced identical rowVersion")
	}
	before := version()
	exec(`UPDATE messages SET effect_disposition = 'unknown' WHERE id = ?`, m.GetId())
	if got := version(); got == before {
		t.Error("effect_disposition edit did not change version")
	}
}

// identityExec executes statement in a store write transaction.
func identityExec(t *testing.T, st *store, statement string, args ...any) {
	t.Helper()
	if err := st.write(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), statement, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// identityColumn reads a nullable string column from messages for row.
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

// Verifies that Append stamps row IDs, timestamps, versions, message UIDs, tool-call UIDs, and pairs results while keeping tool_calls clean.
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
		t.Fatalf("read %d messages (%v), want %d", len(stored), err, len(list))
	}
	uids := map[string]bool{}
	for i, m := range list {
		read := stored[i]
		if m.GetId() != read.GetId() || m.GetUid() != read.GetUid() || m.GetVersion() == "" || m.GetVersion() != read.GetVersion() ||
			!proto.Equal(m.GetTime(), read.GetTime()) {
			t.Errorf("message %q stamped id=%d uid=%q version=%q time=%v; stored id=%d uid=%q version=%q time=%v", m.GetText(), m.GetId(),
				m.GetUid(), m.GetVersion(), m.GetTime(), read.GetId(), read.GetUid(), read.GetVersion(), read.GetTime())
		}
		uids[m.GetUid()] = true
	}
	if len(uids) != len(list) || ask.GetUid() == twin.GetUid() {
		t.Errorf("distinct UIDs = %d, want %d", len(uids), len(list))
	}
	if given.GetUid() != "uid-given" || given.GetId() == 999 || given.GetVersion() == "version-given" {
		t.Errorf("given message after Append: uid=%q id=%d version=%q", given.GetUid(), given.GetId(), given.GetVersion())
	}
	if !ask.GetTime().AsTime().Equal(at.AsTime()) || given.GetTime().AsTime().Before(started.Add(-time.Second)) {
		t.Errorf("message timestamps = %v and %v", ask.GetTime(), given.GetTime())
	}
	first, second := call.GetToolCalls()[0].GetUid(), call.GetToolCalls()[1].GetUid()
	if first == "" || second == "" || first == second || result.GetToolCallUid() != first || stored[3].GetToolCallUid() != first {
		t.Errorf("call UIDs = %q, %q; result paired with %q", first, second, result.GetToolCallUid())
	}
	column := identityColumn(t, st, "tool_calls", call.GetId()).String
	if strings.Contains(column, first) || !strings.Contains(column, `"id":"call-1"`) {
		t.Errorf("tool_calls column = %s", column)
	}
}

// Verifies that rejected appends to compression-closed sessions do not mutate messages and orphan closed sessions reopen cleanly.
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
	// ended returns the session's end_reason, or empty if still open.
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
	// refused verifies Append returns CompressionClosed pointing to tip without mutating list or stored messages.
	refused := func(why, tip string, kept int) {
		t.Helper()
		list := fresh()
		var closed *fault.CompressionClosed
		if err := st.Append(ctx, id, list...); !errors.As(err, &closed) || closed.Session != id || closed.Tip != tip {
			t.Fatalf("append when %s returned %v, want CompressionClosed with tip %s", why, err, tip)
		}
		for i, m := range list {
			if !proto.Equal(m, given[i]) {
				t.Errorf("refused append (%s) mutated message %d to %v", why, i, m)
			}
		}
		if stored, err := st.Messages(ctx, id, sessions.All); err != nil || len(stored) != kept {
			t.Errorf("after refused append (%s), stored count = %d (%v), want %d", why, len(stored), err, kept)
		}
		if reason := ended(id); reason != sessions.EndCompression {
			t.Errorf("after refused append (%s), end_reason = %q", why, reason)
		}
	}
	closeIt := func() {
		t.Helper()
		identityExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	}
	closeIt()
	identityExec(t, st, `INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, 9e9)`, id, st.self()+":turn")
	refused("live compression lock held", id, 0)
	// Expired lock allows reopening the orphaned session, removing the stale lock and appending.
	identityExec(t, st, `UPDATE compression_locks SET expires_at = 2 WHERE session_id = ?`, id)
	if err := st.Append(ctx, id, fresh()...); err != nil {
		t.Fatalf("append to orphaned session returned %v", err)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != len(given) {
		t.Fatalf("reopened session has %d messages (%v), want %d", len(stored), err, len(given))
	}
	if reason := ended(id); reason != "" {
		t.Errorf("reopened orphan end_reason = %q, want empty", reason)
	}
	if locks := readCount(t, st, `SELECT COUNT(*) FROM compression_locks WHERE session_id = ?`, id); locks != 0 {
		t.Errorf("reopened orphan retained %d compression locks", locks)
	}
	closeIt()
	identityExec(t, st, `INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES ('next', 'default',
		'app', ?, ?, ?, 1)`, sessions.RelationContinuation, id, id)
	refused("continuation exists", "next", len(given))
	if onward, err := st.Messages(ctx, "next", sessions.All); err != nil || len(onward) != 0 {
		t.Errorf("refused append wrote %d messages to continuation (%v)", len(onward), err)
	}
}

// Verifies absorbed UID deduplication, NULL encoding when empty, and lenient decoding of malformed stored lists.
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
		t.Errorf("merged absorbed_message_uids = %v", column)
	}
	if column := identityColumn(t, st, "absorbed_message_uids", alone.GetId()); column.Valid {
		t.Errorf("empty absorbed_message_uids = %q, want NULL", column.String)
	}
	stored, err := st.Messages(ctx, id, sessions.All)
	if err != nil || len(stored) != 2 {
		t.Fatalf("read %d messages (%v), want 2", len(stored), err)
	}
	if !slices.Equal(stored[0].GetAbsorbed(), []string{"b", "a"}) || stored[1].GetAbsorbed() != nil {
		t.Errorf("absorbed UIDs = %q and %q", stored[0].GetAbsorbed(), stored[1].GetAbsorbed())
	}
	if stored[0].GetVersion() != merged.GetVersion() || rowVersion(stored[0]) != merged.GetVersion() {
		t.Errorf("merged versions = %q, %q, %q", merged.GetVersion(), stored[0].GetVersion(), rowVersion(stored[0]))
	}
	for text, want := range map[string][]string{`["x", 7, "", "x", "y", null]`: {"x", "y"}, `not json`: nil, `{"x": "y"}`: nil, `"x"`: nil} {
		identityExec(t, st, `UPDATE messages SET absorbed_message_uids = ? WHERE id = ?`, text, alone.GetId())
		read, err := st.Messages(ctx, id, sessions.All)
		if err != nil {
			t.Fatal(err)
		}
		if got := read[1].GetAbsorbed(); !slices.Equal(got, want) {
			t.Errorf("stored %s decoded as %q, want %q", text, got, want)
		}
	}
}

// Verifies positional mapping of tool_call_uids and resilience to non-string entries or malformed JSON.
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
			t.Errorf("withCallUIDs(%s) = %q, want %q", c.text, got, c.want)
		}
	}
}

// Verifies that a nearer un-UIDed call stops pairing instead of falling back to an older call with the same provider ID.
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
		t.Errorf("results paired with %q and %q, want first call UID and empty", olderResult.GetToolCallUid(), late.GetToolCallUid())
	}
	if column := identityColumn(t, st, "tool_call_uid", late.GetId()); column.Valid {
		t.Errorf("late result stored tool_call_uid %q, want NULL", column.String)
	}
}

// Verifies that message, tool-call, and absorbed UIDs survive in-place compaction, continuation, and export/import.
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
			t.Fatalf("after %s, model UIDs = %q, want %q", step, got, want)
		}
		if calls := list[2].GetToolCalls(); len(calls) != 1 || calls[0].GetUid() != uid || list[3].GetToolCallUid() != uid {
			t.Errorf("after %s, calls=%v result ToolCallUid=%q, want %q", step, calls, list[3].GetToolCallUid(), uid)
		}
		if absorbed := list[1].GetAbsorbed(); !slices.Equal(absorbed, []string{"absorbed-uid"}) {
			t.Errorf("after %s, absorbed = %q", step, absorbed)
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
	check("compaction", model, "engine-uid")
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
	check("continuation", childModel, "engine-uid")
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
	check("import", imported, "engine-uid")
}

// Verifies that answeringCall returns the UID of the last matching call with a UID and stops on matching un-UIDed calls.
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
		{"two calls with UIDs", calls("x", "u1", "x", "u2"), "x", "u2", true},
		{"later call without UID", calls("x", "u1", "x", ""), "x", "u1", true},
		{"bridge ID and later part match", calls("x|y", "u1", "y", "u2"), "y", "u2", true},
		{"result matching bridge ID", calls("x|y", "u1", "z", "u2"), "x|y", "u1", true},
		{"calls without UIDs", calls("x", "", "x", ""), "x", "", true},
		{"no matching call", calls("y", "u1"), "x", "", false},
	} {
		if uid, named := answeringCall(c.calls, callSpellings(c.wanted)); uid != c.uid || named != c.named {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", c.label, uid, named, c.uid, c.named)
		}
	}
}

// Verifies that restoreRowIdentity applies stored row UIDs per occurrence while preserving extended fold call UIDs.
func TestRestoreRowIdentityLetsTheStoredIdentityWin(t *testing.T) {
	t.Parallel()
	row := &sessionsv1.Message{Uid: "row", ToolCallUid: "row-call", ToolCalls: []*sessionsv1.ToolCall{{Id: "X", Uid: "r1"}, {Id: "X|item", Uid: "r2"},
		{Id: "Y"}, {Id: "W", Uid: "r4"}}}
	m := &sessionsv1.Message{Uid: "mine", ToolCallUid: "mine-call", ToolCalls: []*sessionsv1.ToolCall{{Id: "X", Uid: "m1"}, {Id: "X"},
		{Id: "X", Uid: "m3"}, {Id: "Y", Uid: "m4"}, {Id: "Z", Uid: "m5"}, {Uid: "m6"}}}
	restoreRowIdentity(m, row)
	if m.GetUid() != "row" || m.GetToolCallUid() != "row-call" {
		t.Errorf("message identity = (%q, %q), want row identity", m.GetUid(), m.GetToolCallUid())
	}
	if got := callUIDList(m.GetToolCalls()); !slices.Equal(got, []string{"r1", "r2", "m3", "m4", "m5", "m6"}) {
		t.Errorf("call UIDs = %q", got)
	}
	bare := &sessionsv1.Message{Uid: "mine", ToolCallUid: "mine-call"}
	restoreRowIdentity(bare, &sessionsv1.Message{})
	if bare.GetUid() != "mine" || bare.GetToolCallUid() != "mine-call" {
		t.Errorf("empty row overwrote UIDs to (%q, %q)", bare.GetUid(), bare.GetToolCallUid())
	}
}

// Verifies that out-of-order results pair with the matching call and repeated provider IDs in one reply share a UID.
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
		t.Fatalf("repeated call UIDs = %q", callUIDList(repeated.GetToolCalls()))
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
			t.Errorf("result %q paired with %q (row %q), want %q", c.result.GetText(), c.result.GetToolCallUid(), row.GetToolCallUid(),
				c.uid)
		}
	}
}

// Verifies row-addressed rewrites preserve row UIDs, update absorbed UIDs, prune dropped call UIDs, and reject unversioned foreign rewrites.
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
			t.Fatalf("%s returned %v (%v)", step, outcomes, err)
		}
		return outcomes[0]
	}

	edited := proto.CloneOf(read[0])
	edited.Uid, edited.Text = "other-uid", "first (edited)"
	batch("edit with mismatched UID", edited, sessions.BatchRepaired)
	prompt := pruneRows(t, st, id, sessions.Model)[0]
	if edited.GetUid() != read[0].GetUid() || prompt.GetUid() != read[0].GetUid() || prompt.GetText() != "first (edited)" {
		t.Errorf("edited UID=%q row UID=%q text=%q, want UID %q", edited.GetUid(), prompt.GetUid(),
			prompt.GetText(), read[0].GetUid())
	}
	survivor := proto.CloneOf(prompt)
	survivor.Uid, survivor.Text, survivor.Absorbed = "", "first, never answered\n\nsecond", []string{read[1].GetUid()}
	batch("merged message without UID", survivor, sessions.BatchRepaired)
	if survivor.GetUid() != read[0].GetUid() {
		t.Errorf("merged message UID = %q, want %q", survivor.GetUid(), read[0].GetUid())
	}
	if column := identityColumn(t, st, "absorbed_message_uids", read[0].GetId()); column.String != `["`+read[1].GetUid()+`"]` {
		t.Errorf("merged row absorbed_message_uids = %v", column)
	}
	if column := identityColumn(t, st, "absorbed_message_uids", read[1].GetId()); column.Valid {
		t.Errorf("absorbed row absorbed_message_uids = %q, want NULL", column.String)
	}
	if model := pruneRows(t, st, id, sessions.Model); !slices.Equal(model[0].GetAbsorbed(), []string{read[1].GetUid()}) || model[1].GetAbsorbed() != nil {
		t.Errorf("read absorbed UIDs = %q and %q", model[0].GetAbsorbed(), model[1].GetAbsorbed())
	}

	kept := read[2].GetToolCalls()[0].GetUid()
	reply := proto.CloneOf(read[2])
	reply.ToolCalls = calls("c1", "")
	batch("reply dropping a call and omitting UID", reply, sessions.BatchRepaired)
	if column := identityColumn(t, st, "tool_call_uids", read[2].GetId()); kept == "" || column.String != `["`+kept+`"]` ||
		reply.GetToolCalls()[0].GetUid() != kept {
		t.Errorf("reply tool_call_uids = %v, call UID = %q, want %q", column, reply.GetToolCalls()[0].GetUid(), kept)
	}
	if n := readCount(t, st, `SELECT tool_call_count FROM sessions WHERE id = ?`, id); n != 6 {
		t.Errorf("session tool_call_count = %d, want 6", n)
	}

	for _, c := range []struct {
		step string
		row  *sessionsv1.Message
		text string
		fold []*sessionsv1.ToolCall
		want []string
	}{
		{"fold extending stored occurrences", read[3], "a", calls("X", "u1", "u2", "u3"), []string{"u1", "u2", "u3"}},
		{"fold with differing or missing occurrence UIDs", read[3], "a", calls("X", "", "w2", "u3"), []string{"u1", "u2", "u3"}},
		{"fold extending single stored UID", read[5], "c", calls("Y", "v1", "v2"), []string{"v1", "v2"}},
	} {
		fold := &sessionsv1.Message{Id: c.row.GetId(), Role: assistant, Text: c.text + "\n\nmore", ToolCalls: c.fold}
		if got := batch(c.step, fold, sessions.BatchAdopted); got.Canonical.GetText() != c.text {
			t.Errorf("%s adopted canonical text = %q, want %q", c.step, got.Canonical.GetText(), c.text)
		}
		if got := callUIDList(fold.GetToolCalls()); !slices.Equal(got, c.want) || fold.GetUid() != c.row.GetUid() {
			t.Errorf("%s stamped UID=%q call UIDs=%q, want %q and %q", c.step, fold.GetUid(), got, c.row.GetUid(), c.want)
		}
		if stored := messageWithUID(pruneRows(t, st, id, sessions.Model), c.row.GetUid()); stored.GetText() != c.text ||
			!slices.Equal(callUIDList(stored.GetToolCalls()), callUIDList(c.row.GetToolCalls())) {
			t.Errorf("%s mutated stored row to text=%q call UIDs=%q", c.step, stored.GetText(), callUIDList(stored.GetToolCalls()))
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id); n != rows {
		t.Errorf("message row count = %d, want %d", n, rows)
	}
}
