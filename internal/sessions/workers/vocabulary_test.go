package workers_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
)

// TestVocabularyValues verifies worker wire constants, key slices, and bounds.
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
		t.Errorf("Sidecars = %q missing %q", workers.Sidecars, contexts.AnchorKey)
	}
	if constructor := []string{sessions.OverridesKey, sessions.SeatsKey}; !slices.Equal(workers.Constructor, constructor) {
		t.Errorf("Constructor = %q, want %q", workers.Constructor, constructor)
	}
	annotation := []string{"_row_id", "timestamp", "_db_row_snapshot", "_canonical_row", "message_uid", "_tool_call_uids", "_tool_call_uid"}
	if !slices.Equal(workers.AnnotationKeys, annotation) {
		t.Errorf("AnnotationKeys = %q, want %q", workers.AnnotationKeys, annotation)
	}
}

// TestMessageFieldsAreTheMessageModel checks that MessageFields matches all proto field names on sessionsv1.Message.
func TestMessageFieldsAreTheMessageModel(t *testing.T) {
	fields := (&sessionsv1.Message{}).ProtoReflect().Descriptor().Fields()
	if len(workers.MessageFields()) != fields.Len() {
		t.Fatalf("MessageFields has %d keys, want %d", len(workers.MessageFields()), fields.Len())
	}
	for _, key := range []string{"role", "text", "tool_calls", "tool_call_id", "id", "time", "uid", "absorbed", "tool_call_uid", "display",
		"version", "sent"} {
		if !slices.Contains(workers.MessageFields(), key) {
			t.Errorf("MessageFields = %q missing %q", workers.MessageFields(), key)
		}
	}
	data, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(&sessionsv1.Message{})
	if err != nil {
		t.Fatalf("marshal message: %v", err)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatalf("unmarshal row: %v", err)
	}
	for key := range row {
		if !slices.Contains(workers.MessageFields(), key) {
			t.Errorf("MessageFields = %q missing emitted key %q", workers.MessageFields(), key)
		}
	}
	if err := protojson.Unmarshal([]byte(`{"role":"ROLE_USER","text":"hi","foreign":1}`), &sessionsv1.Message{}); err == nil {
		t.Error("unmarshaling unknown message field succeeded, want error")
	}
}

// TestAnnotationsFromStoredRows verifies Annotation extraction from stored protobuf messages.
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
		t.Fatalf("Annotations returned %d items for %d messages", len(notes), len(stored))
	}
	first := notes[0]
	if first.Row == nil || *first.Row != 4 || first.At == nil || *first.At != 1.5 || first.Snapshot != "s4" || first.UID != "u4" ||
		first.CallUID != "" || first.Canonical != nil {
		t.Errorf("assistant annotation = %+v, want row 4 at 1.5, snapshot s4, uid u4", first)
	}
	if want := map[string][]string{"c": {"t4"}, "d": {"x1", "x2"}}; !reflect.DeepEqual(first.CallUIDs, want) {
		t.Errorf("CallUIDs = %v, want %v", first.CallUIDs, want)
	}
	data, err := json.Marshal(first)
	if err != nil {
		t.Fatalf("marshal annotation: %v", err)
	}
	want := `{"_row_id":4,"timestamp":1.5,"_db_row_snapshot":"s4","_canonical_row":null,"message_uid":"u4",` +
		`"_tool_call_uids":{"c":"t4","d":["x1","x2"]},"_tool_call_uid":null}`
	if string(data) != want {
		t.Errorf("annotation JSON = %s, want %s", data, want)
	}
	if tool := notes[1]; tool.Row == nil || *tool.Row != 5 || tool.At != nil || tool.CallUID != "t4" || tool.CallUIDs != nil {
		t.Errorf("tool annotation = %+v, want row 5, CallUID t4, nil At/CallUIDs", tool)
	}
	for i, note := range notes[2:] {
		if !reflect.DeepEqual(note, workers.Annotation{}) {
			t.Errorf("unstored annotation %d = %+v, want zero value", i, note)
		}
	}
	if got := workers.Annotations(nil); len(got) != 0 {
		t.Errorf("Annotations(nil) = %v, want empty", got)
	}
}

// TestAnnotationRoundTripsTheWire checks Annotation JSON round-tripping and null-padding on partial payloads.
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
			t.Fatalf("unmarshal %s: %v", wire, err)
		}
		data, err := json.Marshal(note)
		if err != nil {
			t.Fatalf("marshal %s: %v", wire, err)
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
			t.Errorf("round-trip %s -> %s", wire, data)
		}
	}
	var note workers.Annotation
	if err := json.Unmarshal([]byte(`{"_row_id": 6, "extra": true}`), &note); err != nil {
		t.Fatalf("unmarshal partial annotation: %v", err)
	}
	if note.Row == nil || *note.Row != 6 || note.Snapshot != "" || note.CallUIDs != nil || note.Canonical != nil {
		t.Errorf("partial annotation = %+v, want row 6 only", note)
	}
	data, err := json.Marshal(note)
	if err != nil {
		t.Fatalf("marshal partial annotation: %v", err)
	}
	want := `{"_row_id":6,"timestamp":null,"_db_row_snapshot":null,"_canonical_row":null,"message_uid":null,"_tool_call_uids":null,` +
		`"_tool_call_uid":null}`
	if string(data) != want {
		t.Errorf("partial annotation JSON = %s, want %s", data, want)
	}
}

// TestAnnotationRefusesMalformedValues checks that invalid annotation field shapes fail UnmarshalJSON.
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
			t.Errorf("unmarshaling malformed %s succeeded as %+v, want error", wire, note)
		}
	}
}
