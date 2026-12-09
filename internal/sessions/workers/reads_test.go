package workers

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// TestReadVerbsSendTheirPayloads checks that each read sends its operation with the payload the wire carries, key for key in the
// canonical encoding, and reads back the answer the store recorded: the context read gives the whole record with its fork point,
// prompt, tool list and summary state, the lineage read gives every fact with the scope identity pair, and the history read gives the
// messages.
func TestReadVerbsSendTheirPayloads(t *testing.T) {
	ctx := t.Context()
	checkProduced(t, []producedCase{
		{"lineage", func(p Producer) (any, error) { return CompressionLineage(ctx, p, "sess-b") },
			`{"identity":[true,"tui"],"lineage":["sess-a","sess-b"],"readable_ids":["sess-a","sess-b","sess-a"],"resume":"sess-b",` +
				`"root":"sess-a","tip":"sess-b","tool_root":"sess-a"}`,
			OpCompressionLineage, `{"target":"sess-b"}`,
			LineageView{Readable: []string{"sess-a", "sess-b", "sess-a"}, Lineage: []string{"sess-a", "sess-b"}, Root: "sess-a",
				Tip: "sess-b", Resume: "sess-b", Fork: true, Source: "tui", ToolRoot: "sess-a"}},
		{"lineage of a lone session", func(p Producer) (any, error) { return CompressionLineage(ctx, p, "sess-a") },
			`{"identity":[false,""],"lineage":[],"readable_ids":[],"resume":"","root":"","tip":"","tool_root":""}`,
			OpCompressionLineage, `{"target":"sess-a"}`, LineageView{Readable: []string{}, Lineage: []string{}}},
	})

	session := &sessionsv1.Session{Id: "sess-b", Title: "Held", ParentId: "sess-a", Relation: "branch", ForkAfterRowId: 41,
		ModelConfig: `{"max_tokens":5}`, RuntimeGeneration: 3}
	until, failure, recovery := 1790639758.6100938, "boom", -5.0
	state := CompressionState{CooldownUntil: &until, CooldownError: &failure, Fallback: 2, Ineffective: 3, Overload: 1, Recovery: &recovery}
	answer, err := json.Marshal(SessionContext{Session: session, SystemPrompt: "be brief", Tools: `["read_file"]`, Compression: state})
	if err != nil {
		t.Fatalf("the context answer does not encode: %v", err)
	}
	log := &producerLog{answers: []string{string(answer)}}
	read, err := CompressionContext(ctx, log, "sess-b")
	if err != nil {
		t.Fatalf("CompressionContext failed: %v", err)
	}
	if want := (producedWrite{operation: OpCompressionContext, payload: `{"target":"sess-b"}`}); len(log.writes) != 1 || log.writes[0] != want {
		t.Fatalf("CompressionContext sent %q, want one write %q", log.writes, want)
	}
	if !proto.Equal(read.Session, session) || read.SystemPrompt != "be brief" || read.Tools != `["read_file"]` {
		t.Errorf("CompressionContext answered %v, %q, %q, want %v with its prompt and tools", read.Session, read.SystemPrompt, read.Tools, session)
	}
	if read.Session.GetForkAfterRowId() != 41 {
		t.Errorf("the context lost the fork point: %d, want 41", read.Session.GetForkAfterRowId())
	}
	if got := read.Compression; got.CooldownUntil == nil || *got.CooldownUntil != until || got.CooldownError == nil || *got.CooldownError !=
		failure || got.Fallback != 2 || got.Ineffective != 3 || got.Overload != 1 || got.Recovery == nil || *got.Recovery != recovery {
		t.Errorf("CompressionContext answered the summary state %+v, want %+v", got, state)
	}

	messages := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "q", Id: 3},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a", Uid: "u4", Compacted: true, ToolCalls: []*sessionsv1.ToolCall{{Id: "c1", Name: "t"}}},
	}
	answer, err = json.Marshal(History{Messages: messages})
	if err != nil {
		t.Fatalf("the history answer does not encode: %v", err)
	}
	log = &producerLog{answers: []string{string(answer)}}
	got, err := CompressionHistory(ctx, log, HistoryRead{Target: "sess-b", Ancestors: true, RowIDs: true, Compacted: true})
	if err != nil {
		t.Fatalf("CompressionHistory failed: %v", err)
	}
	want := `{"include_ancestors":true,"include_compacted":true,"include_inactive":false,"include_row_ids":true,` +
		`"repair_alternation":false,"target":"sess-b"}`
	if len(log.writes) != 1 || log.writes[0] != (producedWrite{operation: OpCompressionHistory, payload: want}) {
		t.Fatalf("CompressionHistory sent %q, want one write of %s", log.writes, want)
	}
	if len(got) != len(messages) {
		t.Fatalf("CompressionHistory answered %d messages, want %d", len(got), len(messages))
	}
	for i := range messages {
		if !proto.Equal(got[i], messages[i]) {
			t.Errorf("message %d reads back as %v, want %v", i, got[i], messages[i])
		}
	}
}

// TestHistoryReadSendsEverySwitch checks that a history read sends all six keys whatever the switches say, because the store refuses
// a payload with a key missing.
func TestHistoryReadSendsEverySwitch(t *testing.T) {
	payload := HistoryRead{Target: "sess-a", Inactive: true, Repair: true}.Payload()
	keys := slices.Sorted(maps.Keys(payload))
	want := []string{"include_ancestors", "include_compacted", "include_inactive", "include_row_ids", "repair_alternation", "target"}
	if !slices.Equal(keys, want) {
		t.Fatalf("the history payload has the keys %v, want %v", keys, want)
	}
	if payload["include_inactive"] != true || payload["repair_alternation"] != true || payload["include_ancestors"] != false ||
		payload["include_row_ids"] != false || payload["include_compacted"] != false {
		t.Errorf("the history payload is %v, want each switch as set", payload)
	}
	if target := TargetPayload("sess-a"); len(target) != 1 || target["target"] != "sess-a" {
		t.Errorf("TargetPayload is %v, want only the target", target)
	}
}

// TestReadAnswersKeepTheirCompactionKeys checks the keys the store's terminal compaction looks for: a context answer has the session
// key and a history answer the messages key, so both shrink once the execution ends, and a lineage answer has neither, so it stays. A
// lineage answer sends its lists as lists even when they are nil, and a context answer without a record does not encode. A context
// answer without a summary state still names each column of it, with null for a time or a text and 0 for a count.
func TestReadAnswersKeepTheirCompactionKeys(t *testing.T) {
	keysOf := func(v any) map[string]json.RawMessage {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%T does not encode: %v", v, err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(data, &keys); err != nil {
			t.Fatalf("%T does not encode to an object: %s", v, data)
		}
		return keys
	}
	keys := keysOf(SessionContext{Session: &sessionsv1.Session{Id: "s"}})
	if keys["session"] == nil {
		t.Errorf("a context answer has the keys %v, want a session key", keys)
	}
	for key, want := range map[string]string{"compression_failure_cooldown_until": "null", "compression_failure_error": "null",
		"compression_fallback_streak": "0", "compression_ineffective_count": "0", "compression_overload_streak": "0",
		"compression_recovery_deadline": "null"} {
		if string(keys[key]) != want {
			t.Errorf("a context answer without a summary state has %s = %s, want %s", key, keys[key], want)
		}
	}
	if keys := keysOf(History{}); string(keys["messages"]) != "[]" {
		t.Errorf("an empty history answer has the keys %v, want an empty messages list", keys)
	}
	keys = keysOf(LineageView{})
	if _, ok := keys["session"]; ok {
		t.Errorf("a lineage answer has a session key: %v", keys)
	}
	if _, ok := keys["messages"]; ok {
		t.Errorf("a lineage answer has a messages key: %v", keys)
	}
	if string(keys["readable_ids"]) != "[]" || string(keys["lineage"]) != "[]" || string(keys["identity"]) != `[false,""]` {
		t.Errorf("an empty lineage answer is %v, want empty lists and the pair [false, \"\"]", keys)
	}
	if _, err := json.Marshal(SessionContext{SystemPrompt: "p"}); err == nil {
		t.Error("a context answer without a record encoded, want a failure")
	}
}

// TestReadVerbsRefuseUnreadableAnswers checks that an answer without the shape of its read is a permanent store failure and never a
// zero value: a context without its record, a lineage without its lists or its identity pair, and a history without its messages or
// with a row the message model can't read.
func TestReadVerbsRefuseUnreadableAnswers(t *testing.T) {
	ctx := t.Context()
	calls := map[string]func(p Producer) error{
		"context": func(p Producer) error { _, err := CompressionContext(ctx, p, "s"); return err },
		"lineage": func(p Producer) error { _, err := CompressionLineage(ctx, p, "s"); return err },
		"history": func(p Producer) error { _, err := CompressionHistory(ctx, p, HistoryRead{Target: "s"}); return err },
	}
	cases := []struct{ call, answer string }{
		{"context", `{}`}, {"context", `{"session":null}`}, {"context", `{"session":"s"}`}, {"context", `{"session":{"unknown":1}}`},
		{"context", `{"retired":true}`}, {"context", `[1]`}, {"context", `null`},
		{"lineage", `{"readable_ids":[],"lineage":[],"identity":[true]}`},
		{"lineage", `{"readable_ids":[],"lineage":[],"identity":[1,"tui"]}`},
		{"lineage", `{"readable_ids":[],"lineage":[],"identity":[true,2]}`},
		{"lineage", `{"lineage":[],"identity":[true,"tui"]}`}, {"lineage", `{"readable_ids":[],"identity":[true,"tui"]}`},
		{"lineage", `{"readable_ids":"s","lineage":[],"identity":[true,"tui"]}`}, {"lineage", `{"readable_ids":[],"lineage":[]}`},
		{"history", `{}`}, {"history", `{"messages":null}`}, {"history", `{"messages":"m"}`},
		{"history", `{"messages":[{"role":"ROLE_USER","bogus":1}]}`}, {"history", `{"retired":true}`},
	}
	for _, c := range cases {
		err := calls[c.call](&producerLog{answers: []string{c.answer}})
		if !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("%s with the answer %s = %v, want a permanent store failure", c.call, c.answer, err)
		}
	}
}

// TestReadVerbsPassRefusalsOn checks that a refusal from the stream comes back unchanged: a target the execution may not read is
// permission_denied, and a late replay of a read after its execution ended is stale_generation.
func TestReadVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	denied := &producerLog{refusal: fault.Refuse(fault.ReasonPermissionDenied, "", "")}
	if _, err := CompressionContext(ctx, denied, "sess-foreign"); !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("CompressionContext of a foreign target = %v, want permission_denied", err)
	}
	stale := &producerLog{refusal: &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: "e1"}}
	if _, err := CompressionHistory(ctx, stale, HistoryRead{Target: "s"}); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("CompressionHistory after the execution ended = %v, want stale_generation", err)
	}
	if _, err := CompressionLineage(ctx, stale, "s"); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("CompressionLineage on a stale stream = %v, want stale_generation", err)
	}
}

// TestReadOperationsAreOneClosedFamily checks that the read family names each of its three operations once, each a compression
// operation.
func TestReadOperationsAreOneClosedFamily(t *testing.T) {
	ops := ReadOperations()
	if !slices.Equal(ops, []string{OpCompressionContext, OpCompressionLineage, OpCompressionHistory}) {
		t.Fatalf("ReadOperations is %v, want the context, lineage and history reads", ops)
	}
	for _, op := range ops {
		if !strings.HasPrefix(op, "compression.") {
			t.Errorf("ReadOperations names %s, which is not a compression operation", op)
		}
	}
}
