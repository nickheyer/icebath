package workers

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// producedWrite records a write operation and canonical payload sent to producerLog.
type producedWrite struct {
	operation, payload string
}

// producerLog is a test Producer that records writes and returns queued answers or a refusal.
type producerLog struct {
	writes  []producedWrite
	answers []string
	refusal error
}

func (l *producerLog) Persist(_ context.Context, operation string, payload json.RawMessage) (json.RawMessage, error) {
	l.writes = append(l.writes, producedWrite{operation: operation, payload: string(payload)})
	if l.refusal != nil {
		return nil, l.refusal
	}
	if len(l.answers) == 0 {
		return nil, errors.New("no queued answer remaining in producerLog")
	}
	answer := l.answers[0]
	l.answers = l.answers[1:]
	return json.RawMessage(answer), nil
}

// pointTo returns a pointer to a copy of v.
func pointTo[T any](v T) *T {
	return &v
}

// producedCase defines a single verb invocation, mock answer, expected write, and expected result.
type producedCase struct {
	name      string
	call      func(p Producer) (any, error)
	answer    string
	operation string
	payload   string
	want      any
}

// checkProduced runs each case against a fresh producerLog and asserts the emitted write and return value.
func checkProduced(t *testing.T, cases []producedCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			log := &producerLog{answers: []string{c.answer}}
			got, err := c.call(log)
			if err != nil {
				t.Fatalf("verb failed: %v", err)
			}
			want := producedWrite{operation: c.operation, payload: c.payload}
			if len(log.writes) != 1 || log.writes[0] != want {
				t.Fatalf("wrote %q, want %q", log.writes, want)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("returned %#v, want %#v", got, c.want)
			}
		})
	}
}

// TestSessionVerbsSendTheProducerPayload checks canonical JSON payloads and decoded answers for session verbs.
func TestSessionVerbsSendTheProducerPayload(t *testing.T) {
	ctx := t.Context()
	versioned := &ToolPin{Version: "v", Tools: []any{map[string]any{"name": "t"}}, Backend: "local"}
	checkProduced(t, []producedCase{
		{"title", func(p Producer) (any, error) { return SetTitle(ctx, p, pointTo("Mine"), TitleUser) },
			`{"value":true}`, OpTitle, `{"source":"user","title":"Mine"}`, TitleResult{Value: true}},
		{"title cleared", func(p Producer) (any, error) { return SetTitle(ctx, p, nil, TitleLLM) },
			`{"value":false}`, OpTitle, `{"source":"llm","title":null}`, TitleResult{}},
		{"title refused", func(p Producer) (any, error) { return SetTitle(ctx, p, pointTo("Taken"), TitleUser) },
			`{"value":false,"error":"` + TitleUnavailableText + `","title_candidate":"Taken"}`, OpTitle,
			`{"source":"user","title":"Taken"}`, TitleUnavailable("Taken")},
		{"title source", func(p Producer) (any, error) { return SetTitleSource(ctx, p, TitleDerived) },
			`{"value":true}`, OpTitleSource, `{"source":"derived"}`, true},
		{"next title", func(p Producer) (any, error) { return NextTitle(ctx, p, "Held") },
			`{"value":"Held #2"}`, OpNextTitle, `{"base_title":"Held"}`, "Held #2"},
		{"activity", func(p Producer) (any, error) {
			activity := Activity{At: pointTo(1758801600.0), Description: pointTo("tool: x"), Provenance: pointTo("tool")}
			return nil, TouchActivity(ctx, p, activity)
		}, `{"value":null}`, OpActivity, `{"description":"tool: x","provenance":"tool","ts":1758801600.0}`, nil},
		{"activity with store clock", func(p Producer) (any, error) { return nil, TouchActivity(ctx, p, Activity{}) },
			`{"value":null}`, OpActivity, `{"description":null,"provenance":null,"ts":null}`, nil},
		{"activity clear", func(p Producer) (any, error) { return nil, ClearActivity(ctx, p) },
			`{"value":null}`, OpActivityClear, `{}`, nil},
		{"billing route", func(p Producer) (any, error) { return nil, SetBillingRoute(ctx, p, Route{Provider: pointTo("q")}) },
			`{"value":null}`, OpBillingRoute, `{"base_url":null,"billing_mode":null,"provider":"q"}`, nil},
		{"latest api content", func(p Producer) (any, error) {
			return SetLatestAPIContent(ctx, p, []any{map[string]any{"z": 1, "a": 2}}, "sent-2")
		}, `{"value":1}`, OpAPIContent, `{"api_content":"sent-2","content":[{"a":2,"z":1}]}`, 1},
		{"message api content", func(p Producer) (any, error) { return SetMessageAPIContent(ctx, p, 7, "first", "sent") },
			`{"value":0}`, OpMessageAPIContent, `{"api_content":"sent","content":"first","row_id":7}`, 0},
		{"user content", func(p Producer) (any, error) { return SetUserContent(ctx, p, 7, "edited", nil) },
			`{"value":1}`, OpUserContent, `{"content":"edited","row_id":7}`, 1},
		{"user content with display metadata", func(p Producer) (any, error) {
			return SetUserContent(ctx, p, 7, "[withheld]", map[string]any{"withheld_prompt": "typed", "typed_ask": nil})
		}, `{"value":1}`, OpUserContent,
			`{"content":"[withheld]","display_metadata":{"typed_ask":null,"withheld_prompt":"typed"},"row_id":7}`, 1},
		{"user content with empty display metadata", func(p Producer) (any, error) {
			return SetUserContent(ctx, p, 7, "x", map[string]any{})
		}, `{"value":1}`, OpUserContent, `{"content":"x","display_metadata":{},"row_id":7}`, 1},
		{"create with facets", func(p Producer) (any, error) {
			return CreateSession(ctx, p, Create{Source: "contract", Key: pointTo("peer"), Model: pointTo("model-a"),
				Config: map[string]any{"max_tokens": 5}})
		}, `{"value":"sess-a"}`, OpCreate,
			`{"model":"model-a","model_config":{"max_tokens":5},"session_key":"peer","source":"contract"}`, "sess-a"},
		{"create with all facets", func(p Producer) (any, error) {
			return CreateSession(ctx, p, Create{Source: "s", Model: pointTo("m"), SystemPrompt: pointTo("sp"), User: pointTo("u"),
				Key: pointTo("k"), Chat: pointTo("c"), ChatType: pointTo("ct"), Thread: pointTo("th"), Parent: pointTo("pa"),
				Directory: pointTo("d"), Profile: pointTo("pr"), GitRoot: pointTo("g"), Origin: pointTo("o"), Name: pointTo("n"),
				Config: map[string]any{}})
		}, `{"value":"sess-b"}`, OpCreate, `{"chat_id":"c","chat_type":"ct","cwd":"d","display_name":"n","git_repo_root":"g",` +
			`"model":"m","model_config":{},"origin_json":"o","parent_session_id":"pa","profile_name":"pr","session_key":"k",` +
			`"source":"s","system_prompt":"sp","thread_id":"th","user_id":"u"}`, "sess-b"},
		{"create with source only", func(p Producer) (any, error) { return CreateSession(ctx, p, Create{Source: "cli"}) },
			`{"value":"sess-c"}`, OpCreate, `{"source":"cli"}`, "sess-c"},
		{"end", func(p Producer) (any, error) { return nil, EndSession(ctx, p, "user_exit") },
			`{"value":null}`, OpEnd, `{"end_reason":"user_exit"}`, nil},
		{"lifecycle", func(p Producer) (any, error) { return SessionLifecycle(ctx, p) },
			`{"value":"interrupted"}`, OpLifecycle, `{}`, LifecycleInterrupted},
		{"prompt", func(p Producer) (any, error) { return nil, SetSystemPrompt(ctx, p, pointTo("be brief")) },
			`{"value":null}`, OpPrompt, `{"system_prompt":"be brief"}`, nil},
		{"prompt cleared", func(p Producer) (any, error) { return nil, SetSystemPrompt(ctx, p, nil) },
			`{"value":null}`, OpPrompt, `{"system_prompt":null}`, nil},
		{"sidecars", func(p Producer) (any, error) {
			patch := map[string]any{"_usage_anchor": map[string]any{"input": 3}, "_proactive_prune_rearm_tokens": nil}
			return nil, PatchSidecars(ctx, p, patch)
		}, `{"value":null}`, OpSidecars, `{"patch":{"_proactive_prune_rearm_tokens":null,"_usage_anchor":{"input":3}}}`, nil},
		{"sidecars without patch", func(p Producer) (any, error) { return nil, PatchSidecars(ctx, p, nil) },
			`{"value":null}`, OpSidecars, `{"patch":{}}`, nil},
		{"tool pin cleared", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, nil) },
			`{"value":null}`, OpTools, `{"tool_names":null}`, nil},
		{"tool pin as names", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, &ToolPin{Names: []string{"a", "b"}}) },
			`{"value":null}`, OpTools, `{"tool_names":["a","b"]}`, nil},
		{"tool pin empty", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, &ToolPin{}) },
			`{"value":null}`, OpTools, `{"tool_names":[]}`, nil},
		{"tool pin versioned", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, versioned) },
			`{"value":null}`, OpTools, `{"tool_names":{"delegation_backend":"local","tools":[{"name":"t"}],"version":"v"}}`, nil},
		{"tool pin versioned without tools", func(p Producer) (any, error) {
			return nil, SetToolPin(ctx, p, &ToolPin{Names: []string{"ignored"}, Version: "v1", Tools: []any{}})
		}, `{"value":null}`, OpTools, `{"tool_names":{"tools":[],"version":"v1"}}`, nil},
		{"tail role", func(p Producer) (any, error) { return TailRole(ctx, p) },
			`{"value":"user"}`, OpTailRole, `{}`, "user"},
		{"tail role when empty", func(p Producer) (any, error) { return TailRole(ctx, p) },
			`{"value":null}`, OpTailRole, `{}`, ""},
		{"row role", func(p Producer) (any, error) { return RowRole(ctx, p, 3) },
			`{"value":"assistant"}`, OpRowRole, `{"row_id":3}`, "assistant"},
		{"row role when missing", func(p Producer) (any, error) { return RowRole(ctx, p, 999) },
			`{"value":null}`, OpRowRole, `{"row_id":999}`, ""},
	})
}

// TestAppendTranscriptSendsProtoRows verifies protojson row encoding, optional holder field, and decoded AppendResult.
func TestAppendTranscriptSendsProtoRows(t *testing.T) {
	ctx := t.Context()
	messages := []*sessionsv1.Message{
		{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a", Id: 7, Uid: "u7", ToolCallId: "call-1"},
	}
	log := &producerLog{answers: []string{
		`{"count":1,"annotations":[{"_row_id":8,"message_uid":"u8"},{"_row_id":7,"message_uid":"u7"}]}`,
		`{"count":0,"annotations":null}`,
	}}
	result, err := AppendTranscript(ctx, log, messages, nil)
	if err != nil {
		t.Fatalf("AppendTranscript failed: %v", err)
	}
	if result.Count != 1 || len(result.Annotations) != 2 {
		t.Fatalf("AppendTranscript = %d rows, %d annotations, want 1 row, 2 annotations", result.Count, len(result.Annotations))
	}
	for i, want := range []struct {
		row int64
		uid string
	}{{8, "u8"}, {7, "u7"}} {
		if note := result.Annotations[i]; note.Row == nil || *note.Row != want.row || note.UID != want.uid {
			t.Errorf("annotation %d = %+v, want row %d uid %s", i, note, want.row, want.uid)
		}
	}
	want := `{"messages":[{"role":"ROLE_USER","text":"q"},` +
		`{"id":"7","role":"ROLE_ASSISTANT","text":"a","tool_call_id":"call-1","uid":"u7"}]}`
	if log.writes[0] != (producedWrite{operation: OpTranscriptAppend, payload: want}) {
		t.Fatalf("AppendTranscript wrote %q, want %s with %s", log.writes[0], OpTranscriptAppend, want)
	}
	var sent struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(log.writes[0].payload), &sent); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	for i, row := range sent.Messages {
		read := &sessionsv1.Message{}
		if err := protojson.Unmarshal(row, read); err != nil || !proto.Equal(read, messages[i]) {
			t.Errorf("row %d decoded as %v (err=%v), want %v", i, read, err, messages[i])
		}
	}
	if err := protojson.Unmarshal([]byte(`{"role":"ROLE_USER","text":"q","unknown":1}`), &sessionsv1.Message{}); err == nil {
		t.Error("unmarshaling unknown message field succeeded, want error")
	}
	empty, err := AppendTranscript(ctx, log, nil, pointTo("live"))
	if err != nil {
		t.Fatalf("AppendTranscript with holder failed: %v", err)
	}
	if empty.Count != 0 || len(empty.Annotations) != 0 {
		t.Errorf("empty AppendTranscript = %d rows, %d annotations, want 0, 0", empty.Count, len(empty.Annotations))
	}
	if want := `{"messages":[],"turn_lease_holder":"live"}`; log.writes[1].payload != want {
		t.Errorf("AppendTranscript with holder wrote %s, want %s", log.writes[1].payload, want)
	}
}

// TestSessionVerbsRefuseUnreadableAnswers checks that malformed stored responses return fault.ErrPermanent.
func TestSessionVerbsRefuseUnreadableAnswers(t *testing.T) {
	ctx := t.Context()
	calls := map[string]func(p Producer) error{
		"title":     func(p Producer) error { _, err := SetTitle(ctx, p, pointTo("t"), TitleUser); return err },
		"source":    func(p Producer) error { _, err := SetTitleSource(ctx, p, TitleUser); return err },
		"next":      func(p Producer) error { _, err := NextTitle(ctx, p, "t"); return err },
		"clear":     func(p Producer) error { return ClearActivity(ctx, p) },
		"create":    func(p Producer) error { _, err := CreateSession(ctx, p, Create{Source: "cli"}); return err },
		"lifecycle": func(p Producer) error { _, err := SessionLifecycle(ctx, p); return err },
		"role":      func(p Producer) error { _, err := RowRole(ctx, p, 1); return err },
		"append":    func(p Producer) error { _, err := AppendTranscript(ctx, p, nil, nil); return err },
	}
	cases := []struct{ call, answer string }{
		{"title", `{"error":"x"}`}, {"title", `{"value":"yes"}`}, {"title", `{"value":null}`}, {"source", `{}`}, {"source", `{"value":1}`},
		{"next", `{"value":3}`}, {"clear", `{}`}, {"clear", `{"retired":true}`}, {"clear", `[1]`}, {"clear", `null`},
		{"create", `{"value":null}`}, {"create", `{"session":{}}`}, {"source", `{"value":null}`}, {"lifecycle", `{"value":"paused"}`},
		{"lifecycle", `{"value":""}`}, {"role", `{"value":false}`}, {"append", `{"count":1}`}, {"append", `{"annotations":[]}`},
		{"append", `{"count":"1","annotations":[]}`}, {"append", `{"count":1,"annotations":{}}`},
		{"append", `{"count":null,"annotations":[]}`},
	}
	for _, c := range cases {
		err := calls[c.call](&producerLog{answers: []string{c.answer}})
		if !errors.Is(err, fault.ErrPermanent) {
			t.Errorf("%s(%s) = %v, want ErrPermanent", c.call, c.answer, err)
		}
	}
}

// TestSessionVerbsPassRefusalsOn checks that stream refusals propagate unchanged.
func TestSessionVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	stale := &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: "e1"}
	log := &producerLog{refusal: stale}
	if _, err := NextTitle(ctx, log, "Held"); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("NextTitle stale = %v, want stale_generation", err)
	}
	denied := fault.Refuse(fault.ReasonPermissionDenied, "", "")
	log = &producerLog{refusal: denied}
	_, err := AppendTranscript(ctx, log, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER}}, nil)
	if !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("AppendTranscript denied = %v, want permission_denied", err)
	}
}

// TestSessionPayloadWithoutJSONFormIsRefusedUnsent checks invalid_params rejections before sending and exact MaxPayload boundaries.
func TestSessionPayloadWithoutJSONFormIsRefusedUnsent(t *testing.T) {
	ctx := t.Context()
	log := &producerLog{}
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	if err := TouchActivity(ctx, log, Activity{At: pointTo(math.NaN())}); !errors.Is(err, invalid) {
		t.Errorf("TouchActivity(NaN) = %v, want invalid_params", err)
	}
	if _, err := SetLatestAPIContent(ctx, log, math.Inf(1), "x"); !errors.Is(err, invalid) {
		t.Errorf("SetLatestAPIContent(+Inf) = %v, want invalid_params", err)
	}
	if err := PatchSidecars(ctx, log, map[string]any{"_usage_anchor": math.Inf(-1)}); !errors.Is(err, invalid) {
		t.Errorf("PatchSidecars(-Inf) = %v, want invalid_params", err)
	}
	broken := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		{Role: sessionsv1.Role_ROLE_USER, Text: "\xff", Time: &timestamppb.Timestamp{Seconds: 1 << 40}}}
	if _, err := AppendTranscript(ctx, log, broken, nil); !errors.Is(err, invalid) {
		t.Errorf("AppendTranscript out-of-range timestamp = %v, want invalid_params", err)
	}
	room := MaxPayload - len(`{"system_prompt":""}`)
	if err := SetSystemPrompt(ctx, log, pointTo(strings.Repeat("x", room+1))); !errors.Is(err, invalid) {
		t.Errorf("SetSystemPrompt(MaxPayload+1) = %v, want invalid_params", err)
	}
	if len(log.writes) != 0 {
		t.Errorf("refused payloads sent %d writes, want 0", len(log.writes))
	}
	log.answers = []string{`{"value":null}`}
	if err := SetSystemPrompt(ctx, log, pointTo(strings.Repeat("x", room))); err != nil {
		t.Errorf("SetSystemPrompt(MaxPayload) = %v, want nil", err)
	}
	if len(log.writes) != 1 || len(log.writes[0].payload) != MaxPayload {
		t.Errorf("exact MaxPayload sent %d writes, want 1 write of %d bytes", len(log.writes), MaxPayload)
	}
}

// TestAppendTranscriptSendsTextThatIsNotUTF8Replaced verifies invalid UTF-8 scrubbing without mutating caller messages.
func TestAppendTranscriptSendsTextThatIsNotUTF8Replaced(t *testing.T) {
	ctx := t.Context()
	replaced := string(utf8.RuneError)
	sent := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "before\xed\xa0\x80after",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: `{"q":"a` + "\xff\xfe" + `"}`}},
		Carriers:  map[string][]byte{"z\xff": []byte("lost"), "z" + replaced: []byte("kept"), "a\xff": []byte("moved")}}
	original := proto.Clone(sent)
	log := &producerLog{answers: []string{`{"count":1,"annotations":[{}]}`, `{"count":1,"annotations":[{}]}`}}
	for range 2 {
		if _, err := AppendTranscript(ctx, log, []*sessionsv1.Message{sent}, nil); err != nil {
			t.Fatalf("AppendTranscript non-UTF-8 failed: %v", err)
		}
	}
	if len(log.writes) != 2 || log.writes[0] != log.writes[1] {
		t.Fatalf("repeated writes differ: %q", log.writes)
	}
	if !proto.Equal(sent, original) {
		t.Errorf("AppendTranscript mutated caller message to %v", sent)
	}
	var payload struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(log.writes[0].payload), &payload); err != nil || len(payload.Messages) != 1 {
		t.Fatalf("unmarshal payload %s: %v", log.writes[0].payload, err)
	}
	row := &sessionsv1.Message{}
	if err := protojson.Unmarshal(payload.Messages[0], row); err != nil {
		t.Fatalf("unmarshal row %s: %v", payload.Messages[0], err)
	}
	want := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "before" + replaced + "after",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: `{"q":"a` + replaced + `"}`}},
		Carriers:  map[string][]byte{"z" + replaced: []byte("kept"), "a" + replaced: []byte("moved")}}
	if !proto.Equal(row, want) {
		t.Errorf("decoded row = %v, want %v", row, want)
	}
}

// TestTitleUnavailableRecordsTheCandidate checks TitleUnavailable JSON encoding and TitleUnavailableText formatting.
func TestTitleUnavailableRecordsTheCandidate(t *testing.T) {
	data, err := json.Marshal(TitleUnavailable("Taken"))
	if err != nil {
		t.Fatalf("marshal TitleUnavailable: %v", err)
	}
	if want := `{"value":false,"error":"` + TitleUnavailableText + `","title_candidate":"Taken"}`; string(data) != want {
		t.Errorf("TitleUnavailable = %s, want %s", data, want)
	}
	if data, _ := json.Marshal(TitleResult{Value: true}); string(data) != `{"value":true}` {
		t.Errorf("applied TitleResult = %s, want {\"value\":true}", data)
	}
	if !strings.HasSuffix(TitleUnavailableText, ".") {
		t.Errorf("TitleUnavailableText %q must end with a period", TitleUnavailableText)
	}
}

// TestSessionOperationsAreOneClosedFamily checks SessionOperations entries and disjointness from CompressionOperations.
func TestSessionOperationsAreOneClosedFamily(t *testing.T) {
	ops := SessionOperations()
	if len(ops) != 18 {
		t.Errorf("SessionOperations has %d operations, want 18", len(ops))
	}
	seen := map[string]bool{}
	for _, op := range ops {
		if seen[op] {
			t.Errorf("SessionOperations lists %s twice", op)
		}
		seen[op] = true
		if !strings.HasPrefix(op, "session.") && op != OpTranscriptAppend {
			t.Errorf("SessionOperations includes unexpected operation %s", op)
		}
		if slices.Contains(CompressionOperations(), op) {
			t.Errorf("%s appears in both SessionOperations and CompressionOperations", op)
		}
	}
}
