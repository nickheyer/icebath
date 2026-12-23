package transport

import (
	"reflect"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Sample assistant tool call and tool result messages used across lesson tests.
var (
	calling = map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "call_1", "type": "function",
		"function": map[string]any{"name": "search", "arguments": "{}"}}}}
	answer = map[string]any{"role": "tool", "tool_call_id": "call_1", "content": []any{map[string]any{"type": "text", "text": "found",
		"cache_control": map[string]any{"type": "ephemeral"}}}}
)

// Narrower refusal parsers run before broader ones so specific remedies (role alternation, output bounds,
// tool-part markers, mandatory reasoning, carrier collisions, and instruction roles) take precedence.
func TestEachRefusalReaderTeachesItsOwnLesson(t *testing.T) {
	t.Parallel()
	user := func(content any) map[string]any { return map[string]any{"role": "user", "content": content} }
	replay := func(keys map[string]any) map[string]any {
		message := map[string]any{"role": "assistant", "content": "done"}
		for key, value := range keys {
			message[key] = value
		}
		return message
	}
	echoed := provider.Facts{}
	echoed.Refuse(EchoField("reasoning_content"), provider.RemedyOn)
	cases := []struct {
		name   string
		status int
		body   map[string]any
		reason provider.Reason
		sent   map[string]any
		facts  provider.Facts
		want   []Lesson
	}{
		{"adjacent user messages merge", 400, map[string]any{"error": map[string]any{"message": "Conversation roles must alternate."}},
			provider.ReasonRoleAlternation, map[string]any{"messages": []any{user("a"), user("b")}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldAlternation, Remedy: provider.RemedyOn}}},
		{"alternating roles teach nothing", 400, map[string]any{"error": map[string]any{"message": "Conversation roles must " +
			"alternate."}}, provider.ReasonRoleAlternation, map[string]any{"messages": []any{user("a"), replay(nil), user("b")}},
			provider.Facts{}, nil},
		{"output cap below minimum raises cap", 400, map[string]any{"error": map[string]any{
			"message": "max_tokens: must be at least 1024", "param": "max_tokens", "code": "invalid_value"}}, "",
			map[string]any{"messages": []any{}, "max_tokens": 256}, provider.Facts{}, []Lesson{{MinOutput: 1024}}},
		{"exclusive lower bound increments minimum", 400, map[string]any{"error": map[string]any{"message": "max_output_tokens must be greater than 1023"}},
			"", map[string]any{"input": []any{}, "max_output_tokens": 16}, provider.Facts{}, []Lesson{{MinOutput: 1024}}},
		{"unnamed lower bound raises cap", 400, map[string]any{"error": map[string]any{"message": "Expected a value >= 1024"}}, "",
			map[string]any{"messages": []any{}, "max_tokens": 256}, provider.Facts{}, []Lesson{{MinOutput: 1024}}},
		{"tool-result cache markers drop only tool part markers", 400, map[string]any{"type": "error", "error": map[string]any{
			"type": "invalid_request_error", "message": "messages.2.content.0.tool_result.cache_control: Extra inputs are not permitted"}}, "",
			map[string]any{"messages": []any{user("find it"), calling, answer}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldToolPartMarkers, Remedy: provider.RemedyDrop}}},
		{"non-tool cache markers drop all markers", 400, map[string]any{"type": "error", "error": map[string]any{
			"type": "invalid_request_error", "message": "messages.0.content.0.cache_control: Extra inputs are not permitted"}}, "",
			map[string]any{"messages": []any{user([]any{map[string]any{"type": "text", "text": "hi",
				"cache_control": map[string]any{"type": "ephemeral"}}})}}, provider.Facts{},
			[]Lesson{{Field: FieldCacheMarkers, Remedy: provider.RemedyDrop}}},
		{"rejected marker TTL falls back to 5m", 400, map[string]any{"error": map[string]any{
			"message": "system.0.cache_control.ttl: Input should be '5m'"}}, "",
			map[string]any{"messages": []any{}, "system": []any{map[string]any{"type": "text", "text": "Be brief.",
				"cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}}}}, provider.Facts{},
			[]Lesson{{Field: FieldCacheTTL, Remedy: provider.UseValue("5m")}}},
		{"mandatory reasoning enables reasoning_effort", 400, map[string]any{"error": map[string]any{
			"message": "Reasoning is mandatory for this endpoint and cannot be disabled.", "param": "reasoning_effort"}}, "",
			map[string]any{"messages": []any{}, "reasoning_effort": "none"}, provider.Facts{},
			[]Lesson{{Field: provider.FieldReasoningEffort, Remedy: provider.RemedyOn}}},
		{"mandatory reasoning enables reasoning object", 400, map[string]any{"error": map[string]any{
			"message": "Reasoning is mandatory for this endpoint and cannot be disabled."}}, "",
			map[string]any{"input": []any{}, "reasoning": map[string]any{"effort": "none"}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldReasoning, Remedy: provider.RemedyOn}}},
		{"mandatory thinking enables thinking switch", 400, map[string]any{"error": map[string]any{
			"message": "Thinking cannot be disabled for this model."}}, "",
			map[string]any{"messages": []any{}, "thinking": map[string]any{"type": "disabled"}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldThinking, Remedy: provider.RemedyOn}}},
		{"unknown reasoning carrier drops all sent carrier keys", 400, map[string]any{"detail": []any{
			map[string]any{"type": "extra_forbidden", "loc": []any{"body", "messages", 1.0, "reasoning_content"},
				"msg": "Extra inputs are not permitted"}}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning_details": []any{
				map[string]any{"type": "reasoning.text", "text": "thought"}}})}}, provider.Facts{},
			[]Lesson{{Field: provider.CarrierField("reasoning_content"), Remedy: provider.RemedyDrop},
				{Field: provider.CarrierField("reasoning_details"), Remedy: provider.RemedyDrop}}},
		{"required echo carrier is never dropped", 400, map[string]any{"detail": []any{map[string]any{"type": "extra_forbidden",
			"loc": []any{"body", "messages", 1.0, "reasoning_content"}, "msg": "Extra inputs are not permitted"}}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning_details": []any{
				map[string]any{"type": "reasoning.text", "text": "thought"}}})}}, echoed,
			[]Lesson{{Field: provider.CarrierField("reasoning_details"), Remedy: provider.RemedyDrop}}},
		{"single reasoning field constraint drops secondary carrier", 400, map[string]any{"error": map[string]any{
			"message": "Use one reasoning field per message."}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning": "thought"})}},
			provider.Facts{}, []Lesson{{Field: provider.CarrierField("reasoning"), Remedy: provider.RemedyDrop}}},
		{"duplicate field error drops reasoning alias", 400, map[string]any{"error": map[string]any{
			"message": "Failed to deserialize the JSON body: duplicate field `reasoning_content` at line 1 column 412"}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning": "thought"})}},
			provider.Facts{}, []Lesson{{Field: provider.CarrierField("reasoning"), Remedy: provider.RemedyDrop}}},
		{"unsupported role adopts supported instruction role", 400, map[string]any{"error": map[string]any{
			"message": "Unsupported value: 'messages[0].role' does not support 'system' with this model. Supported values are: " +
				"'developer', 'user', and 'assistant'.", "param": "messages[0].role", "code": "unsupported_value"}}, "",
			map[string]any{"messages": []any{map[string]any{"role": "system", "content": "Be brief."}, user("hi")}}, provider.Facts{},
			[]Lesson{{Field: provider.RoleField("system"), Remedy: provider.UseValue("developer")}}},
		{"quoted schema keyword disables strict schema mode", 400, map[string]any{"error": map[string]any{
			"message": "Invalid schema for function 'search': 'pattern' is not permitted."}}, "",
			map[string]any{"messages": []any{}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{
				"name": "search", "parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{
					"type": "string", "pattern": "^a"}}}}}}}, provider.Facts{},
			[]Lesson{{Field: FieldToolSchema, Remedy: provider.RemedyOff}}},
		{"essential tools field is never dropped", 400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'tools'.",
			"param": "tools", "code": "unsupported_parameter"}}, "", map[string]any{"messages": []any{}, "tools": []any{}}, provider.Facts{},
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := refused(c.status, c.body)
			failure.Reason = c.reason
			if got := Lessons(failure, c.sent, c.facts); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// Only request-shape refusals (400, 404, 422, or statusless invalid-request/overflow stream errors) yield lessons;
// rate limits, server errors, and internal icebath errors do not.
func TestOnlyARefusalOfTheRequestIsReadForALesson(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		failure *provider.APIError
		read    bool
	}{
		"HTTP 400":                     {&provider.APIError{StatusCode: 400}, true},
		"HTTP 404":                     {&provider.APIError{StatusCode: 404}, true},
		"HTTP 422":                     {&provider.APIError{StatusCode: 422}, true},
		"stream invalid request error": {&provider.APIError{Kind: provider.ErrInvalidRequest}, true},
		"stream context overflow":      {&provider.APIError{Kind: provider.ErrContextOverflow}, true},
		"stream server error":          {&provider.APIError{Kind: provider.ErrServer}, false},
		"HTTP 429":                     {&provider.APIError{StatusCode: 429}, false},
		"HTTP 500":                     {&provider.APIError{StatusCode: 500}, false},
		"own error":                    {&provider.APIError{StatusCode: 400, Own: true}, false},
	} {
		if _, read := refusalOf(c.failure); read != c.read {
			t.Errorf("%s: refusalOf = %v, want %v", name, read, c.read)
		}
	}
	if _, read := refusalOf(nil); read {
		t.Error("refusalOf(nil) = true, want false")
	}
}

// When FieldAlternation is enabled, adjacent user messages merge without mutating the input slice;
// already alternating slices are returned unmodified without copying.
func TestAdjacentUserMessagesMergeOnceTaught(t *testing.T) {
	t.Parallel()
	text := func(s string) map[string]any { return map[string]any{"type": "text", "text": s} }
	picture := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}}
	messages := []map[string]any{
		{"role": "system", "content": "Be brief."},
		{"role": "user", "content": "first", "name": "kept"},
		{"role": "user", "content": "second"},
		{"role": "assistant", "content": "ok"},
		{"role": "user", "content": []any{picture}},
		{"role": "user", "content": "caption"},
		{"role": "user", "content": ""},
		{"role": "assistant", "content": "seen"},
		{"role": "user", "content": ""},
		{"role": "user", "content": []any{text("parts")}},
		{"role": "user", "content": map[string]any{"odd": true}},
	}
	before := reflect.ValueOf(messages[1]).Pointer()
	if got := Alternate(messages, provider.Facts{}); reflect.ValueOf(got).Pointer() != reflect.ValueOf(messages).Pointer() {
		t.Error("messages changed without FieldAlternation")
	}
	var taught provider.Facts
	taught.Refuse(provider.FieldAlternation, provider.RemedyOn)
	got := Alternate(messages, taught)
	want := []map[string]any{
		{"role": "system", "content": "Be brief."},
		{"role": "user", "content": "first\n\nsecond", "name": "kept"},
		{"role": "assistant", "content": "ok"},
		{"role": "user", "content": []any{picture, text("caption")}},
		{"role": "assistant", "content": "seen"},
		{"role": "user", "content": []any{text("parts")}},
		{"role": "user", "content": map[string]any{"odd": true}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Alternate = %v, want %v", got, want)
	}
	if messages[1]["content"] != "first" || messages[2]["content"] != "second" || reflect.ValueOf(messages[1]).Pointer() != before ||
		len(messages) != 11 {
		t.Errorf("input messages were mutated: %v", messages)
	}
	alternating := []map[string]any{{"role": "user", "content": "a"}, {"role": "assistant", "content": "b"}}
	if got := Alternate(alternating, taught); !slices.EqualFunc(got, alternating, func(a, b map[string]any) bool {
		return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
	}) {
		t.Error("already alternating messages were copied")
	}
}
