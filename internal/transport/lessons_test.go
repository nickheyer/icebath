package transport

import (
	"reflect"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// A replayed assistant turn that called a tool, and its result
var (
	calling = map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "call_1", "type": "function",
		"function": map[string]any{"name": "search", "arguments": "{}"}}}}
	answer = map[string]any{"role": "tool", "tool_call_id": "call_1", "content": []any{map[string]any{"type": "text", "text": "found",
		"cache_control": map[string]any{"type": "ephemeral"}}}}
)

// Each reader takes the refusal it is narrower for before a broader one would, so the first lesson in the code's order is the one the
// request goes again with: a role refusal of two user messages in a row merges them, a cap below the least the model takes raises it, the
// markers on a tool result leave only the tool parts bare, a refused reasoning switch turns reasoning on, a refused reasoning key of the
// replayed turns goes from those turns alone, and a role the refusal names in its list of values is the one the instructions take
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
		{"two user messages in a row merge", 400, map[string]any{"error": map[string]any{"message": "Conversation roles must alternate."}},
			provider.ReasonRoleAlternation, map[string]any{"messages": []any{user("a"), user("b")}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldAlternation, Remedy: provider.RemedyOn}}},
		{"roles that alternate already teach nothing", 400, map[string]any{"error": map[string]any{"message": "Conversation roles must " +
			"alternate."}}, provider.ReasonRoleAlternation, map[string]any{"messages": []any{user("a"), replay(nil), user("b")}},
			provider.Facts{}, nil},
		{"a cap below the least the model takes is raised, the field kept", 400, map[string]any{"error": map[string]any{
			"message": "max_tokens: must be at least 1024", "param": "max_tokens", "code": "invalid_value"}}, "",
			map[string]any{"messages": []any{}, "max_tokens": 256}, provider.Facts{}, []Lesson{{MinOutput: 1024}}},
		{"a bound just above a value", 400, map[string]any{"error": map[string]any{"message": "max_output_tokens must be greater than 1023"}},
			"", map[string]any{"input": []any{}, "max_output_tokens": 16}, provider.Facts{}, []Lesson{{MinOutput: 1024}}},
		{"markers on a tool result leave the tool parts bare", 400, map[string]any{"type": "error", "error": map[string]any{
			"type": "invalid_request_error", "message": "messages.2.content.0.tool_result.cache_control: Extra inputs are not permitted"}}, "",
			map[string]any{"messages": []any{user("find it"), calling, answer}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldToolPartMarkers, Remedy: provider.RemedyDrop}}},
		{"markers nowhere on a tool result go everywhere", 400, map[string]any{"type": "error", "error": map[string]any{
			"type": "invalid_request_error", "message": "messages.0.content.0.cache_control: Extra inputs are not permitted"}}, "",
			map[string]any{"messages": []any{user([]any{map[string]any{"type": "text", "text": "hi",
				"cache_control": map[string]any{"type": "ephemeral"}}})}}, provider.Facts{},
			[]Lesson{{Field: FieldCacheMarkers, Remedy: provider.RemedyDrop}}},
		{"a refused marker lifetime falls back to the short one", 400, map[string]any{"error": map[string]any{
			"message": "system.0.cache_control.ttl: Input should be '5m'"}}, "",
			map[string]any{"messages": []any{}, "system": []any{map[string]any{"type": "text", "text": "Be brief.",
				"cache_control": map[string]any{"type": "ephemeral", "ttl": "1h"}}}}, provider.Facts{},
			[]Lesson{{Field: FieldCacheTTL, Remedy: provider.UseValue("5m")}}},
		{"reasoning a route may not turn off is turned on, never dropped", 400, map[string]any{"error": map[string]any{
			"message": "Reasoning is mandatory for this endpoint and cannot be disabled.", "param": "reasoning_effort"}}, "",
			map[string]any{"messages": []any{}, "reasoning_effort": "none"}, provider.Facts{},
			[]Lesson{{Field: provider.FieldReasoningEffort, Remedy: provider.RemedyOn}}},
		{"a reasoning object turned off is turned on", 400, map[string]any{"error": map[string]any{
			"message": "Reasoning is mandatory for this endpoint and cannot be disabled."}}, "",
			map[string]any{"input": []any{}, "reasoning": map[string]any{"effort": "none"}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldReasoning, Remedy: provider.RemedyOn}}},
		{"a thinking switch turned off is turned on", 400, map[string]any{"error": map[string]any{
			"message": "Thinking cannot be disabled for this model."}}, "",
			map[string]any{"messages": []any{}, "thinking": map[string]any{"type": "disabled"}}, provider.Facts{},
			[]Lesson{{Field: provider.FieldThinking, Remedy: provider.RemedyOn}}},
		{"a reasoning key a schema does not know goes with every key the turns carried", 400, map[string]any{"detail": []any{
			map[string]any{"type": "extra_forbidden", "loc": []any{"body", "messages", 1.0, "reasoning_content"},
				"msg": "Extra inputs are not permitted"}}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning_details": []any{
				map[string]any{"type": "reasoning.text", "text": "thought"}}})}}, provider.Facts{},
			[]Lesson{{Field: provider.CarrierField("reasoning_content"), Remedy: provider.RemedyDrop},
				{Field: provider.CarrierField("reasoning_details"), Remedy: provider.RemedyDrop}}},
		{"a key every turn must echo is never refused", 400, map[string]any{"detail": []any{map[string]any{"type": "extra_forbidden",
			"loc": []any{"body", "messages", 1.0, "reasoning_content"}, "msg": "Extra inputs are not permitted"}}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning_details": []any{
				map[string]any{"type": "reasoning.text", "text": "thought"}}})}}, echoed,
			[]Lesson{{Field: provider.CarrierField("reasoning_details"), Remedy: provider.RemedyDrop}}},
		{"one reasoning field per message drops the other", 400, map[string]any{"error": map[string]any{
			"message": "Use one reasoning field per message."}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning": "thought"})}},
			provider.Facts{}, []Lesson{{Field: provider.CarrierField("reasoning"), Remedy: provider.RemedyDrop}}},
		{"a key a schema reads twice drops its other name", 400, map[string]any{"error": map[string]any{
			"message": "Failed to deserialize the JSON body: duplicate field `reasoning_content` at line 1 column 412"}}, "",
			map[string]any{"messages": []any{user("a"), replay(map[string]any{"reasoning_content": "thought", "reasoning": "thought"})}},
			provider.Facts{}, []Lesson{{Field: provider.CarrierField("reasoning"), Remedy: provider.RemedyDrop}}},
		{"a role the refusal lists another for takes that one", 400, map[string]any{"error": map[string]any{
			"message": "Unsupported value: 'messages[0].role' does not support 'system' with this model. Supported values are: " +
				"'developer', 'user', and 'assistant'.", "param": "messages[0].role", "code": "unsupported_value"}}, "",
			map[string]any{"messages": []any{map[string]any{"role": "system", "content": "Be brief."}, user("hi")}}, provider.Facts{},
			[]Lesson{{Field: provider.RoleField("system"), Remedy: provider.UseValue("developer")}}},
		{"a quoted schema word of the tools", 400, map[string]any{"error": map[string]any{
			"message": "Invalid schema for function 'search': 'pattern' is not permitted."}}, "",
			map[string]any{"messages": []any{}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{
				"name": "search", "parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{
					"type": "string", "pattern": "^a"}}}}}}}, provider.Facts{},
			[]Lesson{{Field: FieldToolSchema, Remedy: provider.RemedyOff}}},
		{"the tools themselves are never taken out", 400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'tools'.",
			"param": "tools", "code": "unsupported_parameter"}}, "", map[string]any{"messages": []any{}, "tools": []any{}}, provider.Facts{},
			nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			failure := refused(c.status, c.body)
			failure.Reason = c.reason
			if got := Lessons(failure, c.sent, c.facts); !reflect.DeepEqual(got, c.want) {
				t.Errorf("read as %v, want %v", got, c.want)
			}
		})
	}
}

// Only a refusal of the request's shape is read for a lesson: a 400, 404 or 422, or an error in the stream that refuses the request. A
// throttle, a server error and icebath's own words are never read as one
func TestOnlyARefusalOfTheRequestIsReadForALesson(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		failure *provider.APIError
		read    bool
	}{
		"a 400":                         {&provider.APIError{StatusCode: 400}, true},
		"a 404":                         {&provider.APIError{StatusCode: 404}, true},
		"a 422":                         {&provider.APIError{StatusCode: 422}, true},
		"a stream error of the request": {&provider.APIError{Kind: provider.ErrInvalidRequest}, true},
		"a stream error of the size":    {&provider.APIError{Kind: provider.ErrContextOverflow}, true},
		"a stream error of the server":  {&provider.APIError{Kind: provider.ErrServer}, false},
		"a 429":                         {&provider.APIError{StatusCode: 429}, false},
		"a 500":                         {&provider.APIError{StatusCode: 500}, false},
		"icebath's own words":           {&provider.APIError{StatusCode: 400, Own: true}, false},
	} {
		if _, read := refusalOf(c.failure); read != c.read {
			t.Errorf("%s read %v, want %v", name, read, c.read)
		}
	}
	if _, read := refusalOf(nil); read {
		t.Error("no error was read")
	}
}

// Once a refusal taught that the template takes no two user messages in a row, every run of them goes as one message: texts joined by a
// blank line, part lists one after the other, a text beside parts as a text part on its side, and an empty text left out. The messages
// given are never changed, and without the lesson they go as they are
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
		t.Error("messages were changed with no lesson")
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
		t.Errorf("merged as %v", got)
	}
	if messages[1]["content"] != "first" || messages[2]["content"] != "second" || reflect.ValueOf(messages[1]).Pointer() != before ||
		len(messages) != 11 {
		t.Errorf("the messages given were changed: %v", messages)
	}
	alternating := []map[string]any{{"role": "user", "content": "a"}, {"role": "assistant", "content": "b"}}
	if got := Alternate(alternating, taught); !slices.EqualFunc(got, alternating, func(a, b map[string]any) bool {
		return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
	}) {
		t.Error("messages that alternate were copied")
	}
}
