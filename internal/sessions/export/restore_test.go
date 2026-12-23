package export

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// restoredFrom reads a JSONL backup and returns transcripts in import batch order.
func restoredFrom(t *testing.T, data []byte) []*sessionsv1.Transcript {
	t.Helper()
	backup, err := ReadBackup(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.Problems) > 0 {
		t.Fatalf("unexpected backup problems: %v", backup.Problems)
	}
	var out []*sessionsv1.Transcript
	if err := backup.Batches(backup.Sessions(), func(batch []*sessionsv1.Transcript) error {
		out = append(out, batch...)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// restoredCallUIDs returns the tool call UIDs on m in call order.
func restoredCallUIDs(m *sessionsv1.Message) []string {
	var out []string
	for _, call := range m.GetToolCalls() {
		out = append(out, call.GetUid())
	}
	return out
}

// Verify that backup/restore round-trips message UIDs, absorbed UIDs, tool call UIDs,
// observed flags, once keys, admissions, refusal notices, and reactions.
func TestRestoreReadsTheIdentityColumns(t *testing.T) {
	at := timestamppb.New(time.Unix(100, 0))
	given := &sessionsv1.Transcript{Session: &sessionsv1.Session{Id: "s1", Profile: "default", Source: "app"}, Messages: []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Uid: "u-call", Absorbed: []string{"a1", "a2"}, Time: at,
			ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "f", Arguments: "{}", Uid: "c1"}, {Id: "call-2", Name: "f", Arguments: "{}"}}},
		{Role: sessionsv1.Role_ROLE_TOOL, Uid: "u-result", Text: "out", ToolCallId: "call-1", ToolCallUid: "c1", Observed: true,
			Once: "completion:a", Admission: "a", Refused: "The model refused this message.", Time: at,
			Reactions: []*sessionsv1.Reaction{{Emoji: "+1", Author: "user", At: at, Seen: true}}},
	}}
	data, err := JSONL([]*sessionsv1.Transcript{given})
	if err != nil {
		t.Fatal(err)
	}
	restored := restoredFrom(t, data)
	if len(restored) != 1 || len(restored[0].GetMessages()) != 2 {
		t.Fatalf("restored = %v, want 1 transcript with 2 messages", restored)
	}
	call, result := restored[0].GetMessages()[0], restored[0].GetMessages()[1]
	if call.GetUid() != "u-call" || !slices.Equal(call.GetAbsorbed(), []string{"a1", "a2"}) || !slices.Equal(restoredCallUIDs(call), []string{"c1", ""}) {
		t.Errorf("call: uid=%q absorbed=%q callUIDs=%q", call.GetUid(), call.GetAbsorbed(), restoredCallUIDs(call))
	}
	if result.GetUid() != "u-result" || result.GetToolCallUid() != "c1" || !result.GetObserved() || result.GetOnce() != "completion:a" ||
		result.GetAdmission() != "a" || result.GetRefused() != "The model refused this message." {
		t.Errorf("result: uid=%q callUID=%q observed=%v once=%q admission=%q notice=%q", result.GetUid(), result.GetToolCallUid(),
			result.GetObserved(), result.GetOnce(), result.GetAdmission(), result.GetRefused())
	}
	if reactions := result.GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != "+1" || reactions[0].GetAuthor() != "user" ||
		!reactions[0].GetSeen() || !reactions[0].GetAt().AsTime().Equal(at.AsTime()) {
		t.Errorf("reactions = %v", reactions)
	}
}

// Verify lenient decoding of identity columns, JSON-string-encoded arrays, deduplicated absorbed UIDs,
// and non-string call UID entries without failing the overall line restore.
func TestRestoreReadsIdentityLeniently(t *testing.T) {
	line := `{"id": "s1", "messages": [` +
		`{"role": "assistant", "message_uid": "u1", "absorbed_message_uids": "[\"a\", \"\", \"a\", 7, \"b\"]",` +
		` "tool_calls": "[{\"id\": \"call-1\", \"function\": {\"name\": \"f\", \"arguments\": \"{}\"}}]", "tool_call_uids": "[\"c1\"]"},` +
		`{"role": "tool", "message_uid": 7, "tool_call_uid": "c1", "tool_call_id": "call-1"},` +
		`{"role": "assistant", "message_uid": "", "absorbed_message_uids": "not json", "tool_calls": "not json",` +
		` "tool_call_uids": {"call-1": "c1"}, "tool_call_uid": ["x"]},` +
		`{"role": "assistant", "absorbed_message_uids": ["b", 1, "b", null], "tool_calls": [{"id": "call-2", "function": {"name": "g",` +
		` "arguments": "{}"}}, {"id": "call-3", "function": {"name": "g", "arguments": "{}"}}], "tool_call_uids": [5, "c3"]}` +
		`]}` + "\n"
	restored := restoredFrom(t, []byte(line))
	if len(restored) != 1 || len(restored[0].GetMessages()) != 4 {
		t.Fatalf("restored = %v, want 1 transcript with 4 messages", restored)
	}
	messages := restored[0].GetMessages()
	if m := messages[0]; m.GetUid() != "u1" || !slices.Equal(m.GetAbsorbed(), []string{"a", "b"}) || len(m.GetToolCalls()) != 1 ||
		m.GetToolCalls()[0].GetId() != "call-1" || !slices.Equal(restoredCallUIDs(m), []string{"c1"}) {
		t.Errorf("JSON-string arrays: uid=%q absorbed=%q calls=%v", m.GetUid(), m.GetAbsorbed(), m.GetToolCalls())
	}
	if m := messages[1]; m.GetUid() != "" || m.GetToolCallUid() != "c1" {
		t.Errorf("non-string message_uid=%q callUID=%q", m.GetUid(), m.GetToolCallUid())
	}
	if m := messages[2]; m.GetUid() != "" || m.GetAbsorbed() != nil || m.GetToolCalls() != nil || m.GetToolCallUid() != "" {
		t.Errorf("malformed fields: uid=%q absorbed=%q calls=%v callUID=%q", m.GetUid(), m.GetAbsorbed(),
			m.GetToolCalls(), m.GetToolCallUid())
	}
	if m := messages[3]; !slices.Equal(m.GetAbsorbed(), []string{"b"}) || !slices.Equal(restoredCallUIDs(m), []string{"", "c3"}) {
		t.Errorf("mixed array items: absorbed=%q callUIDs=%q", m.GetAbsorbed(), restoredCallUIDs(m))
	}
}

// Verify that ReadBackup reports line numbers for invalid JSON, empty IDs, NaN costs, duplicate IDs,
// invalid roles, and oversized lines while skipping blank lines and BOMs.
func TestReadBackupNamesEveryLineItCantRestore(t *testing.T) {
	long := `{"id": "long", "title": "` + strings.Repeat("x", lineCap) + `"}`
	data := string(byteOrderMark) + `{"id": "good", "started_at": 1700000000}` + "\n" +
		"not json\n" +
		`{"id": ""}` + "\n" +
		`{"id": "nan", "estimated_cost_usd": NaN}` + "\n" +
		"\n" +
		`{"id": "good"}` + "\n" +
		`{"id": "role", "messages": [{"role": "developer", "content": "x"}]}` + "\n" +
		`{"id": "titled", "title": "t", "title_source": "robot"}` + "\n" +
		long + "\n" +
		`{"id": "last"}`
	backup, err := ReadBackup(strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, problem := range backup.Problems {
		lines = append(lines, problem.Line)
	}
	if !slices.Equal(lines, []int{2, 3, 4, 6, 7, 9}) || backup.Sessions() != 3 {
		t.Fatalf("problems at lines %v with %d valid sessions, want [2 3 4 6 7 9] and 3: %v", lines,
			backup.Sessions(), backup.Problems)
	}
	if problem := backup.Problems[2]; problem.Session != "nan" || !strings.Contains(problem.Error, "session.estimated_cost_usd") ||
		!strings.HasPrefix(problem.String(), "Line 4, session nan: ") {
		t.Errorf("NaN cost problem = %q", problem.String())
	}
	if problem := backup.Problems[3]; problem.Session != "good" {
		t.Errorf("duplicate ID problem = %q", problem.String())
	}
}

// Verify that ReadBackup resets duplicate-ID tracking across ImportMaxSessions payload boundaries.
func TestReadBackupChecksEachPayloadOnItsOwn(t *testing.T) {
	var b strings.Builder
	for i := range sessions.ImportMaxSessions + 1 {
		id := fmt.Sprintf("s%d", i)
		if i == sessions.ImportMaxSessions {
			id = "s0"
		}
		fmt.Fprintf(&b, `{"id": %q}`+"\n", id)
	}
	data := b.String()
	backup, err := ReadBackup(strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.Problems) != 0 || backup.Sessions() != sessions.ImportMaxSessions+1 {
		t.Fatalf("backup: %d sessions, problems=%v", backup.Sessions(), backup.Problems)
	}
}

// Verify that Batches orders parents before children and groups full continuation chains together.
func TestBatchesKeepAChainWhole(t *testing.T) {
	data := `{"id": "c2", "parent_session_id": "c1", "relation": "continuation"}` + "\n" +
		`{"id": "other"}` + "\n" +
		`{"id": "c1", "parent_session_id": "root", "relation": "continuation"}` + "\n" +
		`{"id": "root", "end_reason": "compression"}` + "\n" +
		`{"id": "branch", "parent_session_id": "root", "relation": "branch"}` + "\n"
	backup, err := ReadBackup(strings.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	if len(backup.Problems) != 0 {
		t.Fatalf("unexpected problems: %v", backup.Problems)
	}
	var batches [][]string
	if err := backup.Batches(1, func(batch []*sessionsv1.Transcript) error {
		var ids []string
		for _, transcript := range batch {
			ids = append(ids, transcript.GetSession().GetId())
		}
		batches = append(batches, ids)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"root", "c1", "c2"}, {"other"}, {"branch"}}
	if !slices.EqualFunc(batches, want, slices.Equal) {
		t.Errorf("batches = %v, want %v", batches, want)
	}
}

// Verify lenient value coercion during restore: out-of-range ints, non-finite costs, string flags/numbers,
// out-of-window ended_at fallback, and multipart content decoding.
func TestRestoreReadsValuesAsUpstreamWritesThem(t *testing.T) {
	line := `{"id": "s", "started_at": "1700000000", "ended_at": 5e12, "message_count": Infinity, "rewind_count": 99999999999999999999,` +
		` "archived": "1", "pinned": 0, "hidden": true, "messages": [{"role": "user", "token_count": "3", "timestamp": 1700000100,` +
		` "content": [{"type": "text", "text": "look"}, {"type": "image_url", "image_url": {"url": "data:image/png;base64,AAEC"}},` +
		` {"type": "file", "name": "f"}], "spent": {"estimated_cost_usd": NaN, "input_tokens": 4}}]}`
	restored := restoredFrom(t, []byte(line))
	if len(restored) != 1 || len(restored[0].GetMessages()) != 1 {
		t.Fatalf("restored = %v, want 1 transcript with 1 message", restored)
	}
	s, m := restored[0].GetSession(), restored[0].GetMessages()[0]
	if s.GetMessages() != 0 || s.GetRewinds() != 0 || !s.GetArchived() || s.GetPinned() || !s.GetHidden() {
		t.Errorf("session: count=%d rewinds=%d archived=%v pinned=%v hidden=%v", s.GetMessages(), s.GetRewinds(),
			s.GetArchived(), s.GetPinned(), s.GetHidden())
	}
	if s.GetCreated().AsTime().Unix() != 1_700_000_000 || s.GetEnded().AsTime().Unix() != 1_700_000_100 {
		t.Errorf("session timestamps: created=%v ended=%v", s.GetCreated().AsTime(), s.GetEnded().AsTime())
	}
	if m.GetTokens() != 3 || m.GetText() != "look\n"+`{"type":"file","name":"f"}` || len(m.GetMedia()) != 1 ||
		m.GetMedia()[0].GetMimeType() != "image/png" || !bytes.Equal(m.GetMedia()[0].GetData(), []byte{0, 1, 2}) {
		t.Errorf("message: tokens=%d text=%q media=%v", m.GetTokens(), m.GetText(), m.GetMedia())
	}
	if spent := m.GetSpent(); spent.GetEstimatedCost() != 0 || spent.GetInput() != 4 {
		t.Errorf("spent = %v", spent)
	}
}
