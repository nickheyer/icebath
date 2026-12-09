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

	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// producedWrite is one write a producerLog took: the operation and its payload as sent.
type producedWrite struct {
	operation, payload string
}

// producerLog is a Producer that keeps every write it takes and answers each with the next stored result in answers, or with refusal
// when it is set.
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
		return nil, errors.New("the log has no stored result left to answer with")
	}
	answer := l.answers[0]
	l.answers = l.answers[1:]
	return json.RawMessage(answer), nil
}

// pointTo returns a pointer to a copy of v.
func pointTo[T any](v T) *T {
	return &v
}

// producedCase is one typed verb call, the stored result its producer answers with, the write the call must send and the value it
// must answer.
type producedCase struct {
	name      string
	call      func(p Producer) (any, error)
	answer    string
	operation string
	payload   string
	want      any
}

// checkProduced runs each case on its own producerLog and checks the one write it sends, byte for byte, and the value it answers.
func checkProduced(t *testing.T, cases []producedCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			log := &producerLog{answers: []string{c.answer}}
			got, err := c.call(log)
			if err != nil {
				t.Fatalf("the verb failed: %v", err)
			}
			want := producedWrite{operation: c.operation, payload: c.payload}
			if len(log.writes) != 1 || log.writes[0] != want {
				t.Fatalf("the verb sent %q, want one write %q", log.writes, want)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("the verb answered %#v, want %#v", got, c.want)
			}
		})
	}
}

// TestSessionVerbsSendTheProducerPayload checks that each session verb sends its operation with the payload the wire carries, key for
// key in the canonical encoding: keys that are always present go out as null when unset, keys that are present only when given stay
// out, and numbers keep their Python form, so a resend digests the same as the first write. Each verb also reads its answer back.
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
		{"activity at the store clock", func(p Producer) (any, error) { return nil, TouchActivity(ctx, p, Activity{}) },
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
		{"create with every facet", func(p Producer) (any, error) {
			return CreateSession(ctx, p, Create{Source: "s", Model: pointTo("m"), SystemPrompt: pointTo("sp"), User: pointTo("u"),
				Key: pointTo("k"), Chat: pointTo("c"), ChatType: pointTo("ct"), Thread: pointTo("th"), Parent: pointTo("pa"),
				Directory: pointTo("d"), Profile: pointTo("pr"), GitRoot: pointTo("g"), Origin: pointTo("o"), Name: pointTo("n"),
				Config: map[string]any{}})
		}, `{"value":"sess-b"}`, OpCreate, `{"chat_id":"c","chat_type":"ct","cwd":"d","display_name":"n","git_repo_root":"g",` +
			`"model":"m","model_config":{},"origin_json":"o","parent_session_id":"pa","profile_name":"pr","session_key":"k",` +
			`"source":"s","system_prompt":"sp","thread_id":"th","user_id":"u"}`, "sess-b"},
		{"create with source alone", func(p Producer) (any, error) { return CreateSession(ctx, p, Create{Source: "cli"}) },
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
		{"sidecars without a patch", func(p Producer) (any, error) { return nil, PatchSidecars(ctx, p, nil) },
			`{"value":null}`, OpSidecars, `{"patch":{}}`, nil},
		{"tool pin cleared", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, nil) },
			`{"value":null}`, OpTools, `{"tool_names":null}`, nil},
		{"tool pin as names", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, &ToolPin{Names: []string{"a", "b"}}) },
			`{"value":null}`, OpTools, `{"tool_names":["a","b"]}`, nil},
		{"tool pin with no names", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, &ToolPin{}) },
			`{"value":null}`, OpTools, `{"tool_names":[]}`, nil},
		{"tool pin versioned", func(p Producer) (any, error) { return nil, SetToolPin(ctx, p, versioned) },
			`{"value":null}`, OpTools, `{"tool_names":{"delegation_backend":"local","tools":[{"name":"t"}],"version":"v"}}`, nil},
		{"tool pin versioned with no tools", func(p Producer) (any, error) {
			return nil, SetToolPin(ctx, p, &ToolPin{Names: []string{"ignored"}, Version: "v1", Tools: []any{}})
		}, `{"value":null}`, OpTools, `{"tool_names":{"tools":[],"version":"v1"}}`, nil},
		{"tail role", func(p Producer) (any, error) { return TailRole(ctx, p) },
			`{"value":"user"}`, OpTailRole, `{}`, "user"},
		{"tail role of no message", func(p Producer) (any, error) { return TailRole(ctx, p) },
			`{"value":null}`, OpTailRole, `{}`, ""},
		{"row role", func(p Producer) (any, error) { return RowRole(ctx, p, 3) },
			`{"value":"assistant"}`, OpRowRole, `{"row_id":3}`, "assistant"},
		{"row role of no message", func(p Producer) (any, error) { return RowRole(ctx, p, 999) },
			`{"value":null}`, OpRowRole, `{"row_id":999}`, ""},
	})
}

// TestAppendTranscriptSendsProtoRows checks the transcript.append payload: each message goes out as its protojson object with the
// proto field names, which reads back to the same message and refuses a field the message model lacks, the holder key is there only
// when a holder is given, and the answer gives the count and one annotation for each message sent.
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
		t.Fatalf("AppendTranscript answered %d rows with %d annotations, want 1 row with 2 annotations", result.Count,
			len(result.Annotations))
	}
	for i, want := range []struct {
		row int64
		uid string
	}{{8, "u8"}, {7, "u7"}} {
		if note := result.Annotations[i]; note.Row == nil || *note.Row != want.row || note.UID != want.uid {
			t.Errorf("annotation %d reads as %+v, want row %d with uid %s", i, note, want.row, want.uid)
		}
	}
	want := `{"messages":[{"role":"ROLE_USER","text":"q"},` +
		`{"id":"7","role":"ROLE_ASSISTANT","text":"a","tool_call_id":"call-1","uid":"u7"}]}`
	if log.writes[0] != (producedWrite{operation: OpTranscriptAppend, payload: want}) {
		t.Fatalf("AppendTranscript sent %q, want %s with %s", log.writes[0], OpTranscriptAppend, want)
	}
	var sent struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(log.writes[0].payload), &sent); err != nil {
		t.Fatalf("the payload does not decode: %v", err)
	}
	for i, row := range sent.Messages {
		read := &sessionsv1.Message{}
		if err := protojson.Unmarshal(row, read); err != nil || !proto.Equal(read, messages[i]) {
			t.Errorf("row %d reads back as %v (%v), want %v", i, read, err, messages[i])
		}
	}
	if err := protojson.Unmarshal([]byte(`{"role":"ROLE_USER","text":"q","unknown":1}`), &sessionsv1.Message{}); err == nil {
		t.Error("a row with a field the message model lacks reads back, want a failure")
	}
	empty, err := AppendTranscript(ctx, log, nil, pointTo("live"))
	if err != nil {
		t.Fatalf("AppendTranscript with a holder failed: %v", err)
	}
	if empty.Count != 0 || len(empty.Annotations) != 0 {
		t.Errorf("an empty append answered %d rows with %d annotations, want none", empty.Count, len(empty.Annotations))
	}
	if want := `{"messages":[],"turn_lease_holder":"live"}`; log.writes[1].payload != want {
		t.Errorf("AppendTranscript with a holder sent %s, want %s", log.writes[1].payload, want)
	}
}

// TestSessionVerbsRefuseUnreadableAnswers checks that a stored result without the key its operation answers with, or with a value of
// another type, is a permanent store failure and never a zero value.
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
			t.Errorf("%s with the answer %s = %v, want a permanent store failure", c.call, c.answer, err)
		}
	}
}

// TestSessionVerbsPassRefusalsOn checks that a refusal from the stream comes back unchanged, so a caller tells a stale epoch or
// generation and a refused proof apart with errors.Is.
func TestSessionVerbsPassRefusalsOn(t *testing.T) {
	ctx := t.Context()
	stale := &fault.Stale{Kind: fault.StaleGeneration, Entity: "worker_execution", ID: "e1"}
	log := &producerLog{refusal: stale}
	if _, err := NextTitle(ctx, log, "Held"); !errors.Is(err, fault.ErrStaleGeneration) {
		t.Errorf("NextTitle on a stale stream = %v, want stale_generation", err)
	}
	denied := fault.Refuse(fault.ReasonPermissionDenied, "", "")
	log = &producerLog{refusal: denied}
	_, err := AppendTranscript(ctx, log, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER}}, nil)
	if !errors.Is(err, fault.ErrProofRejected) {
		t.Errorf("AppendTranscript on a refused proof = %v, want permission_denied", err)
	}
}

// TestSessionPayloadWithoutJSONFormIsRefusedUnsent checks that a payload with NaN or an infinity, which JSON has no form for, a message
// with a time past the year 9999, which protojson has no form for, and a payload one byte past MaxPayload are invalid_params refusals
// before anything is sent, so the stream keeps its next sequence free, while a payload of exactly MaxPayload bytes goes out.
func TestSessionPayloadWithoutJSONFormIsRefusedUnsent(t *testing.T) {
	ctx := t.Context()
	log := &producerLog{}
	invalid := fault.Refuse(fault.ReasonInvalidParams, "", "")
	if err := TouchActivity(ctx, log, Activity{At: pointTo(math.NaN())}); !errors.Is(err, invalid) {
		t.Errorf("TouchActivity at NaN = %v, want invalid_params", err)
	}
	if _, err := SetLatestAPIContent(ctx, log, math.Inf(1), "x"); !errors.Is(err, invalid) {
		t.Errorf("SetLatestAPIContent with an infinity = %v, want invalid_params", err)
	}
	if err := PatchSidecars(ctx, log, map[string]any{"_usage_anchor": math.Inf(-1)}); !errors.Is(err, invalid) {
		t.Errorf("PatchSidecars with an infinity = %v, want invalid_params", err)
	}
	broken := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		{Role: sessionsv1.Role_ROLE_USER, Text: "\xff", Time: &timestamppb.Timestamp{Seconds: 1 << 40}}}
	if _, err := AppendTranscript(ctx, log, broken, nil); !errors.Is(err, invalid) {
		t.Errorf("AppendTranscript of a time past the year 9999 = %v, want invalid_params", err)
	}
	room := MaxPayload - len(`{"system_prompt":""}`)
	if err := SetSystemPrompt(ctx, log, pointTo(strings.Repeat("x", room+1))); !errors.Is(err, invalid) {
		t.Errorf("SetSystemPrompt one byte past MaxPayload = %v, want invalid_params", err)
	}
	if len(log.writes) != 0 {
		t.Errorf("the refused payloads sent %d writes, want nothing sent", len(log.writes))
	}
	log.answers = []string{`{"value":null}`}
	if err := SetSystemPrompt(ctx, log, pointTo(strings.Repeat("x", room))); err != nil {
		t.Errorf("SetSystemPrompt at exactly MaxPayload = %v, want it sent", err)
	}
	if len(log.writes) != 1 || len(log.writes[0].payload) != MaxPayload {
		t.Errorf("the payload at the bound sent %d writes, want one write of %d bytes", len(log.writes), MaxPayload)
	}
}

// TestAppendTranscriptSendsTextThatIsNotUTF8Replaced ports upstream's transcript_rows_keep_the_stored_content_encoding: a message with
// text that is not UTF-8, here a lone surrogate in the three bytes WTF-8 gives it, at the top, in a tool call and in a map key, goes out
// with each run of such bytes replaced by U+FFFD, the way the store keeps the text, and is not refused. The caller's message keeps its
// text, a key that is UTF-8 keeps its entry over a key that becomes the same, and the resend sends the same bytes.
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
			t.Fatalf("AppendTranscript of text that is not UTF-8 failed: %v", err)
		}
	}
	if len(log.writes) != 2 || log.writes[0] != log.writes[1] {
		t.Fatalf("the two sends of the message differ: %q", log.writes)
	}
	if !proto.Equal(sent, original) {
		t.Errorf("the send changed the caller's message to %v", sent)
	}
	var payload struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(log.writes[0].payload), &payload); err != nil || len(payload.Messages) != 1 {
		t.Fatalf("the payload %s does not decode to one row: %v", log.writes[0].payload, err)
	}
	row := &sessionsv1.Message{}
	if err := protojson.Unmarshal(payload.Messages[0], row); err != nil {
		t.Fatalf("the row %s does not read back: %v", payload.Messages[0], err)
	}
	want := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "before" + replaced + "after",
		ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: `{"q":"a` + replaced + `"}`}},
		Carriers:  map[string][]byte{"z" + replaced: []byte("kept"), "a" + replaced: []byte("moved")}}
	if !proto.Equal(row, want) {
		t.Errorf("the row reads back as %v, want %v", row, want)
	}
}

// TestTitleUnavailableRecordsTheCandidate checks the refused title result the store records: false, the error text and the candidate,
// in the keys the next title check reads, and an empty candidate left out.
func TestTitleUnavailableRecordsTheCandidate(t *testing.T) {
	data, err := json.Marshal(TitleUnavailable("Taken"))
	if err != nil {
		t.Fatalf("the result does not encode: %v", err)
	}
	if want := `{"value":false,"error":"` + TitleUnavailableText + `","title_candidate":"Taken"}`; string(data) != want {
		t.Errorf("TitleUnavailable encodes as %s, want %s", data, want)
	}
	if data, _ := json.Marshal(TitleResult{Value: true}); string(data) != `{"value":true}` {
		t.Errorf("an applied title encodes as %s, want {\"value\":true}", data)
	}
	if !strings.HasSuffix(TitleUnavailableText, ".") {
		t.Errorf("TitleUnavailableText %q is not a sentence", TitleUnavailableText)
	}
}

// TestSessionOperationsAreOneClosedFamily checks that the session family names each operation once, that every name is a session or
// transcript operation, and that it shares no name with the compression family.
func TestSessionOperationsAreOneClosedFamily(t *testing.T) {
	ops := SessionOperations()
	if len(ops) != 18 {
		t.Errorf("SessionOperations has %d operations, want 18", len(ops))
	}
	seen := map[string]bool{}
	for _, op := range ops {
		if seen[op] {
			t.Errorf("SessionOperations names %s twice", op)
		}
		seen[op] = true
		if !strings.HasPrefix(op, "session.") && op != OpTranscriptAppend {
			t.Errorf("SessionOperations names %s, which is not a session operation", op)
		}
		if slices.Contains(CompressionOperations(), op) {
			t.Errorf("%s is in both the session and the compression family", op)
		}
	}
}
