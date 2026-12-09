package workers_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
)

// TestVocabularyValues pins the shared values of the worker wire: the child separator, the two bounds, the sidecar keys with the renamed
// thinking key, the constructor keys of the session settings and the order of the annotation keys.
func TestVocabularyValues(t *testing.T) {
	if workers.ChildSeparator != "/child:" {
		t.Errorf("ChildSeparator = %q, want /child:", workers.ChildSeparator)
	}
	if workers.MaxPayload != 4*1024*1024 || workers.MaxBatch != 1000 {
		t.Errorf("MaxPayload, MaxBatch = %d, %d, want 4194304, 1000", workers.MaxPayload, workers.MaxBatch)
	}
	sidecars := []string{"_usage_anchor", "_context_route", "_proactive_prune_rearm_tokens", "_proactive_prune_cold_credit",
		"_rejected_thinking", "_worktrees", "_fallback_probe_at"}
	if !slices.Equal(workers.Sidecars, sidecars) {
		t.Errorf("Sidecars = %q, want %q", workers.Sidecars, sidecars)
	}
	if !slices.Contains(workers.Sidecars, contexts.AnchorKey) {
		t.Errorf("Sidecars = %q lacks the usage anchor key %q", workers.Sidecars, contexts.AnchorKey)
	}
	if constructor := []string{sessions.OverridesKey, sessions.SeatsKey}; !slices.Equal(workers.Constructor, constructor) {
		t.Errorf("Constructor = %q, want the session settings and seats keys %q", workers.Constructor, constructor)
	}
	annotation := []string{"_row_id", "timestamp", "_db_row_snapshot", "_canonical_row", "message_uid", "_tool_call_uids", "_tool_call_uid"}
	if !slices.Equal(workers.AnnotationKeys, annotation) {
		t.Errorf("AnnotationKeys = %q, want %q", workers.AnnotationKeys, annotation)
	}
}

// TestMessageFieldsAreTheMessageModel checks that the closed key set of a wire row is the message model: every proto field name, each
// key a row of a message with every field present writes, and a row with a key outside the set fails to read back.
func TestMessageFieldsAreTheMessageModel(t *testing.T) {
	fields := (&sessionsv1.Message{}).ProtoReflect().Descriptor().Fields()
	if len(workers.MessageFields) != fields.Len() {
		t.Fatalf("MessageFields has %d keys, the message model has %d fields", len(workers.MessageFields), fields.Len())
	}
	for _, key := range []string{"role", "text", "tool_calls", "tool_call_id", "id", "time", "uid", "absorbed", "tool_call_uid", "display",
		"version", "sent"} {
		if !slices.Contains(workers.MessageFields, key) {
			t.Errorf("MessageFields = %q lacks %q", workers.MessageFields, key)
		}
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(&sessionsv1.Message{})
	if err != nil {
		t.Fatalf("marshal a message: %v", err)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatalf("read the row back: %v", err)
	}
	for key := range row {
		if !slices.Contains(workers.MessageFields, key) {
			t.Errorf("a wire row writes %q, which MessageFields = %q lacks", key, workers.MessageFields)
		}
	}
	if err := protojson.Unmarshal([]byte(`{"role":"ROLE_USER","text":"hi","foreign":1}`), &sessionsv1.Message{}); err == nil {
		t.Error("a row with a key outside MessageFields read back as a message")
	}
}

// TestAnnotationsFromStoredRows checks the annotation of each stored message: the row id, the time, the row version, the uid, one uid
// for the calls of one reply that repeat a provider id, each uid for an id repeated by a fold, no entry for a call without an id or a
// uid, and the uid of the call a tool result answers. A message the write did not store has every value absent.
func TestAnnotationsFromStoredRows(t *testing.T) {
	stored := []*sessionsv1.Message{
		{Id: 4, Time: timestamppb.New(time.Unix(1, 500_000_000)), Version: "s4", Uid: "u4", Role: sessionsv1.Role_ROLE_ASSISTANT,
			ToolCalls: []*sessionsv1.ToolCall{{Id: "c", Uid: "t4"}, {Id: "c", Uid: "t4"}, {Id: "d", Uid: "x1"}, {Id: "d", Uid: "x2"},
				{Id: "", Uid: "z"}, {Id: "e", Uid: ""}}},
		{Id: 5, Uid: "u5", Role: sessionsv1.Role_ROLE_TOOL, ToolCallUid: "t4"},
		{Role: sessionsv1.Role_ROLE_USER},
		nil,
	}
	notes := workers.Annotations(stored)
	if len(notes) != len(stored) {
		t.Fatalf("Annotations gave %d annotations for %d messages", len(notes), len(stored))
	}
	first := notes[0]
	if first.Row == nil || *first.Row != 4 || first.At == nil || *first.At != 1.5 || first.Snapshot != "s4" || first.UID != "u4" ||
		first.CallUID != "" || first.Canonical != nil {
		t.Errorf("the annotation of the assistant row = %+v, want row 4 at 1.5 with version s4 and uid u4", first)
	}
	if want := map[string][]string{"c": {"t4"}, "d": {"x1", "x2"}}; !reflect.DeepEqual(first.CallUIDs, want) {
		t.Errorf("the call uids = %v, want %v", first.CallUIDs, want)
	}
	data, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal the annotation: %v", err)
	}
	want := `{"_row_id":4,"timestamp":1.5,"_db_row_snapshot":"s4","_canonical_row":null,"message_uid":"u4",` +
		`"_tool_call_uids":{"c":"t4","d":["x1","x2"]},"_tool_call_uid":null}`
	if string(data) != want {
		t.Errorf("the annotation on the wire = %s, want %s", data, want)
	}
	if tool := notes[1]; tool.Row == nil || *tool.Row != 5 || tool.At != nil || tool.CallUID != "t4" || tool.CallUIDs != nil {
		t.Errorf("the annotation of the tool row = %+v, want row 5 answering call t4 with no time and no call uids", tool)
	}
	for i, note := range notes[2:] {
		if !reflect.DeepEqual(note, workers.Annotation{}) {
			t.Errorf("the annotation of unstored message %d = %+v, want every value absent", i, note)
		}
	}
	if got := workers.Annotations(nil); len(got) != 0 {
		t.Errorf("Annotations(nil) = %v, want none", got)
	}
}

// TestAnnotationRoundTripsTheWire checks that an annotation read from the wire writes the same wire back: every value set, a stored row
// with its marker, a call id with a list of uids, and an annotation with only a row id, whose other keys come back null and in order.
func TestAnnotationRoundTripsTheWire(t *testing.T) {
	cases := []string{
		`{"_row_id": 4, "timestamp": 1.5, "_db_row_snapshot": "s4", "_canonical_row": {"content": "won", "_content_only": true}, ` +
			`"message_uid": "u4", "_tool_call_uids": {"c": "t4"}, "_tool_call_uid": null}`,
		`{"_row_id": 7, "timestamp": null, "_db_row_snapshot": null, "_canonical_row": null, "message_uid": "u7", ` +
			`"_tool_call_uids": {"d": ["x1", "x2"], "e": "y"}, "_tool_call_uid": "t1"}`,
	}
	for _, wire := range cases {
		var note workers.Annotation
		if err := json.Unmarshal([]byte(wire), &note); err != nil {
			t.Fatalf("read %s: %v", wire, err)
		}
		data, err := json.Marshal(note)
		if err != nil {
			t.Fatalf("write back %s: %v", wire, err)
		}
		sent, err := jsonx.DecodeLoose([]byte(wire))
		if err != nil {
			t.Fatalf("decode %s: %v", wire, err)
		}
		back, err := jsonx.DecodeLoose(data)
		if err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		if !jsonx.Equal(sent, back) {
			t.Errorf("the annotation %s came back as %s", wire, data)
		}
	}
	var note workers.Annotation
	if err := json.Unmarshal([]byte(`{"_row_id": 6, "extra": true}`), &note); err != nil {
		t.Fatalf("read a partial annotation: %v", err)
	}
	if note.Row == nil || *note.Row != 6 || note.Snapshot != "" || note.CallUIDs != nil || note.Canonical != nil {
		t.Errorf("a partial annotation reads as %+v, want only row 6", note)
	}
	data, err := json.Marshal(note)
	if err != nil {
		t.Fatalf("write back a partial annotation: %v", err)
	}
	want := `{"_row_id":6,"timestamp":null,"_db_row_snapshot":null,"_canonical_row":null,"message_uid":null,"_tool_call_uids":null,` +
		`"_tool_call_uid":null}`
	if string(data) != want {
		t.Errorf("a partial annotation writes %s, want %s", data, want)
	}
}

// TestAnnotationRefusesMalformedValues checks that a stored row that is not an object and call uids that are neither uids nor lists of
// uids fail to read.
func TestAnnotationRefusesMalformedValues(t *testing.T) {
	for _, wire := range []string{
		`{"_canonical_row": 3}`,
		`{"_canonical_row": ["a"]}`,
		`{"_tool_call_uids": ["c"]}`,
		`{"_tool_call_uids": {"c": 3}}`,
		`{"_tool_call_uids": {"c": null}}`,
		`{"_tool_call_uids": {"c": []}}`,
		`{"_tool_call_uids": {"c": [1]}}`,
		`{"_row_id": "4"}`,
	} {
		var note workers.Annotation
		if err := json.Unmarshal([]byte(wire), &note); err == nil {
			t.Errorf("the annotation %s read as %+v, want a failure", wire, note)
		}
	}
}
