package transport

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	transportconfig "github.com/nickheyer/icebath/v2/internal/transport/config"
)

// A models host of the test's own: what it was told it holds in memory, and every model is known only by what the test states
type knownHost struct {
	stated  provider.Facts
	learned map[string]provider.Facts
	paces   [][2]time.Duration
	floor   models.Floor
}

func newKnown(stated provider.Facts) *knownHost {
	return &knownHost{stated: stated, learned: map[string]provider.Facts{}}
}

func (h *knownHost) Facts(_ context.Context, _ *config.Config, route provider.Route) provider.Facts {
	facts := h.stated.Clone()
	facts.Fill(h.learned[route.Model])
	facts.ID = route.Model
	return facts
}

func (h *knownHost) Learned(_ *config.Config, route provider.Route) provider.Facts {
	return h.learned[route.Model].Clone()
}

func (h *knownHost) Learn(_ *config.Config, route provider.Route, change func(learned *provider.Facts)) {
	facts := h.learned[route.Model].Clone()
	change(&facts)
	h.learned[route.Model] = facts
}

func (h *knownHost) Observe(_ *config.Config, _ provider.Route, first, silence time.Duration) {
	h.paces = append(h.paces, [2]time.Duration{first, silence})
}

func (h *knownHost) TimeoutFloor(*config.Config, provider.Route) models.Floor {
	return h.floor
}

func (h *knownHost) Prefixed(context.Context, *config.Config, provider.Route, string) bool {
	return false
}

func (h *knownHost) ImageCost(*config.Config, provider.Route) (int, bool) {
	return 0, false
}

// settings returns a profile of the test's own with the transport settings in place.
func settings(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	transportconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// refused returns the error of a refusal with the status and the error body, as the classifier makes it.
func refused(status int, body map[string]any) *provider.APIError {
	message := scalar(errorObject(body)["message"])
	if message == "" {
		message = scalar(body["message"])
	}
	return &provider.APIError{Provider: "vendor", Model: "model-a", StatusCode: status, Message: message, Body: body, Code: errorCode(body),
		Kind: provider.ErrInvalidRequest}
}

// Each refusal is read from its structured parts and its words into the field it refused and what to send instead, whatever provider or
// model it came from
func TestARefusalIsReadIntoALesson(t *testing.T) {
	assistant := map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"id": "call_0123456789abcdef",
		"type": "function", "function": map[string]any{"name": "search", "arguments": "{}"}}}}
	cases := []struct {
		name   string
		status int
		body   map[string]any
		sent   map[string]any
		want   Lesson
	}{
		{"a field another one stands in for", 400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'max_tokens' is " +
			"not supported with this model. Use 'max_completion_tokens' instead.", "type": "invalid_request_error", "param": "max_tokens",
			"code": "unsupported_parameter"}},
			map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 100},
			Lesson{Field: "max_tokens", Remedy: provider.Rename("max_completion_tokens")}},
		{"an effort the model does not take", 400, map[string]any{"error": map[string]any{"message": "Unsupported value: 'reasoning.effort' " +
			"does not support 'minimal' with this model. Supported values are: 'low', 'medium', and 'high'.", "type": "invalid_request_error",
			"param": "reasoning.effort", "code": "unsupported_value"}},
			map[string]any{"model": "model-a", "input": []any{}, "reasoning": map[string]any{"effort": "minimal", "summary": "auto"}},
			Lesson{Field: provider.FieldReasoningObjectEffort, Remedy: provider.OneOf("low", "medium", "high")}},
		{"a sampling field held at its default", 400, map[string]any{"error": map[string]any{"message": "Unsupported value: 'temperature' does " +
			"not support 0.2 with this model. Only the default (1) value is supported.", "param": "temperature", "code": "unsupported_value"}},
			map[string]any{"model": "model-a", "messages": []any{}, "temperature": 0.2},
			Lesson{Field: provider.FieldTemperature, Remedy: provider.UseValue(1.0)}},
		{"reasoning the model has none of", 400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'reasoning.effort' " +
			"is not supported with this model.", "param": "reasoning.effort", "code": "unsupported_parameter"}},
			map[string]any{"model": "model-a", "input": []any{}, "reasoning": map[string]any{"effort": "medium"}},
			Lesson{Field: provider.FieldReasoning, Remedy: provider.RemedyDrop}},
		{"tool call ids of another shape", 400, map[string]any{"object": "error", "message": "Tool call id was call_0123456789abcdef but " +
			"must be a-z, A-Z, 0-9, with a length of 9.", "type": "invalid_request_error"},
			map[string]any{"model": "vendor/model-b", "messages": []any{assistant, map[string]any{"role": "tool",
				"tool_call_id": "call_0123456789abcdef", "content": "found"}}},
			Lesson{Field: FieldToolCallIDs, Remedy: provider.UseValue(9)}},
		{"reasoning every replayed turn must carry", 400, map[string]any{"error": map[string]any{"message": "Missing `reasoning_content` " +
			"field in the assistant message at message index 1.", "type": "invalid_request_error"}},
			map[string]any{"model": "model-a", "messages": []any{map[string]any{"role": "user", "content": "hi"}, assistant}},
			Lesson{Field: EchoField("reasoning_content"), Remedy: provider.RemedyOn}},
		{"a role the instructions can't go under", 400, map[string]any{"error": map[string]any{"message": "Unsupported value: " +
			"'messages[0].role' does not support 'system' with this model.", "param": "messages[0].role", "code": "unsupported_value"}},
			map[string]any{"model": "model-a", "messages": []any{map[string]any{"role": "system", "content": "Be brief."},
				map[string]any{"role": "user", "content": "hi"}}},
			Lesson{Field: provider.RoleField("system"), Remedy: provider.RemedyDrop}},
		{"a schema keyword", 400, map[string]any{"error": map[string]any{"message": "Invalid schema for function 'search': 'anyOf' is " +
			"not supported.", "type": "invalid_request_error"}},
			map[string]any{"model": "model-a", "messages": []any{}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{
				"name": "search", "parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"anyOf": []any{
					map[string]any{"type": "string"}, map[string]any{"type": "null"}}}}}}}}},
			Lesson{Field: FieldToolSchema, Remedy: provider.RemedyOff}},
		{"cache markers", 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
			"message": "messages.0.content.0.cache_control: Extra inputs are not permitted"}},
			map[string]any{"model": "model-a", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text",
				"text": "hi", "cache_control": map[string]any{"type": "ephemeral"}}}}}},
			Lesson{Field: FieldCacheMarkers, Remedy: provider.RemedyDrop}},
		{"the model's output ceiling", 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
			"message": "max_tokens: 128000 > 64000, which is the maximum allowed number of output tokens for model-a"}},
			map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 128000},
			Lesson{MaxOutput: 64000}},
		{"a tier the model is not served at", 400, map[string]any{"error": map[string]any{"message": "The service_tier 'priority' is not " +
			"available for this model.", "type": "invalid_request_error"}},
			map[string]any{"model": "model-a", "messages": []any{}, "service_tier": "priority"},
			Lesson{Field: provider.TierRefusal("priority"), Remedy: provider.RemedyDrop}},
		{"a field inside a list, named in another case", 400, map[string]any{"error": map[string]any{"code": 400.0, "message": "Invalid JSON " +
			"payload received. Unknown name \"id\" at 'contents[1].parts[0].function_call': Cannot find field.", "status": "INVALID_ARGUMENT"}},
			map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}},
				map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "search", "id": "c1",
					"args": map[string]any{}}}}}}},
			Lesson{Field: "contents.parts.functionCall.id", Remedy: provider.RemedyDrop}},
		{"a field a validating server locates", 422, map[string]any{"detail": []any{map[string]any{"type": "extra_forbidden",
			"loc": []any{"body", "stream_options"}, "msg": "Extra inputs are not permitted", "input": map[string]any{}}}},
			map[string]any{"model": "model-a", "messages": []any{}, "stream_options": map[string]any{"include_usage": true}},
			Lesson{Field: "stream_options", Remedy: provider.RemedyDrop}},
		{"a field nested below the top, named alone", 400, map[string]any{"message": "The request was refused: extraneous key [temperature] " +
			"is not permitted"},
			map[string]any{"messages": []any{}, "inferenceConfig": map[string]any{"temperature": 0.7, "maxTokens": 100}},
			Lesson{Field: "inferenceConfig.temperature", Remedy: provider.RemedyDrop}},
		{"tools the model takes none of", 400, map[string]any{"message": "This model doesn't support tool use."},
			map[string]any{"messages": []any{}, "toolConfig": map[string]any{"tools": []any{map[string]any{"toolSpec": map[string]any{
				"name": "search"}}}}},
			Lesson{NoTools: true}},
	}
	for _, c := range cases {
		lessons := Lessons(refused(c.status, c.body), c.sent, provider.Facts{ID: "model-a"})
		if len(lessons) != 1 || lessons[0] != c.want {
			t.Errorf("%s: read as %v, want %v", c.name, lessons, c.want)
		}
	}
	// A refusal that names nothing the request carries teaches nothing, and the essential fields of a request are never taken out
	for name, body := range map[string]map[string]any{
		"words about nothing sent": {"error": map[string]any{"message": "Unsupported parameter: 'logprobs' is not supported with this model.",
			"param": "logprobs", "code": "unsupported_parameter"}},
		"the messages themselves": {"error": map[string]any{"message": "Unsupported parameter: 'messages'.", "param": "messages",
			"code": "unsupported_parameter"}},
	} {
		if lessons := Lessons(refused(400, body), map[string]any{"model": "model-a", "messages": []any{}}, provider.Facts{}); len(lessons) > 0 {
			t.Errorf("%s taught %v", name, lessons)
		}
	}
}

// A refusal in comes back as the changed request and the lesson recorded for the model, so the next request for it starts in the right
// shape; a lesson already known is not sent again, and an error that is no refusal of the request teaches nothing
func TestARefusalChangesTheRequestAndIsRecorded(t *testing.T) {
	models := newKnown(provider.Facts{})
	route := provider.Route{Provider: "vendor", Model: "model-a", Mode: provider.ModeChatCompletions}
	cfg := &config.Config{}
	known := Know(context.Background(), models, cfg, route, "")
	sent := map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 100}
	failure := refused(400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'max_tokens' is not supported with " +
		"this model. Use 'max_completion_tokens' instead.", "param": "max_tokens", "code": "unsupported_parameter"}})
	if !known.Taught(failure, sent) {
		t.Fatal("the refusal taught nothing")
	}
	if got := models.learned["model-a"].Refused["max_tokens"]; got != provider.Rename("max_completion_tokens") {
		t.Errorf("the lesson recorded is %q", got)
	}
	rebuilt := known.Facts.ApplyRefused(map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 100})
	if want := map[string]any{"model": "model-a", "messages": []any{}, "max_completion_tokens": 100}; !reflect.DeepEqual(rebuilt, want) {
		t.Errorf("the request goes again as %v", rebuilt)
	}
	if next := Know(context.Background(), models, cfg, route, ""); next.Facts.Refused["max_tokens"] == "" {
		t.Error("the next request for the model does not start from the lesson")
	}
	if known.Taught(failure, sent) {
		t.Error("a lesson already known sent the request again")
	}
	if known.Taught(&provider.APIError{StatusCode: 429, Message: "Slow down.", Kind: provider.ErrRateLimit}, sent) {
		t.Error("a rate limit was read as a refusal of the request")
	}
	if known.Taught(errors.New("connection reset"), sent) {
		t.Error("a broken connection was read as a refusal of the request")
	}
}

// A refusal of a role, of tool call ids or of the reasoning a turn carries changes the messages the next build sends
func TestARoleRefusedIsFoldedOrRenamed(t *testing.T) {
	messages := []map[string]any{{"role": "system", "content": "Be brief."}, {"role": "user", "content": "hi"}}
	var folded provider.Facts
	folded.Refuse(provider.RoleField("system"), provider.RemedyDrop)
	if got, want := Roles(messages, folded), []map[string]any{{"role": "user", "content": "Be brief.\n\nhi"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("a refused role sends %v", got)
	}
	var renamed provider.Facts
	renamed.Refuse(provider.RoleField("system"), provider.UseValue("developer"))
	if got := Roles(messages, renamed); got[0]["role"] != "developer" || messages[0]["role"] != "system" {
		t.Errorf("a role the refusal named sends %v, leaving %v", got, messages)
	}
	if got := Roles(messages, provider.Facts{}); !reflect.DeepEqual(got, messages) {
		t.Errorf("roles nothing refused were changed to %v", got)
	}
}

// Cache markers go when a source says the model caches, and when none says either way on an API that takes them; a refusal of them or a
// source that says it caches nothing sends none, a refused lifetime falls back to the shorter one, and a server on this machine gets none
// unless a source says otherwise
func TestCacheMarkersFollowTheFacts(t *testing.T) {
	cfg := settings(t)
	if err := cfg.Set(transportconfig.PromptCacheTTL, transportconfig.CacheLong); err != nil {
		t.Fatal(err)
	}
	r := &Registry{}
	request := &provider.Request{Model: "model-a", Tools: []map[string]any{{"type": "function", "function": map[string]any{"name": "tool_a"}}}}
	anthropic := provider.Route{Provider: "vendor", Model: "model-a", Mode: provider.ModeAnthropicMessages, BaseURL: "https://api.example.test"}
	chat := provider.Route{Provider: "vendor", Model: "model-a", Mode: provider.ModeChatCompletions, BaseURL: "https://api.example.test/v1"}
	local := chat
	local.Local = true
	refusedMarkers := provider.Facts{}
	refusedMarkers.Refuse(FieldCacheMarkers, provider.RemedyDrop)
	refusedTTL := provider.Facts{Caching: provider.Yes}
	refusedTTL.Refuse(FieldCacheTTL, provider.UseValue("5m"))
	cases := []struct {
		name   string
		route  provider.Route
		facts  provider.Facts
		on     bool
		native bool
		ttl    string
	}{
		{"unknown on the Anthropic Messages API", anthropic, provider.Facts{}, true, true, transportconfig.CacheLong},
		{"unknown on chat completions", chat, provider.Facts{}, true, false, transportconfig.CacheLong},
		{"unknown on a server on this machine", local, provider.Facts{}, false, false, transportconfig.CacheLong},
		{"stated on a server on this machine", local, provider.Facts{Caching: provider.Yes}, true, false, transportconfig.CacheLong},
		{"stated as none", chat, provider.Facts{Caching: provider.No}, false, false, transportconfig.CacheLong},
		{"refused", anthropic, refusedMarkers, false, false, ""},
		{"a refused lifetime", anthropic, refusedTTL, true, true, transportconfig.CacheShort},
	}
	for _, c := range cases {
		got := r.Caching(cfg, request, c.route, c.facts)
		if got.On != c.on || got.On && got.Native != c.native || c.ttl != "" && got.TTL != c.ttl {
			t.Errorf("%s: caching %+v", c.name, got)
		}
	}
	if (*Registry)(nil).CacheTime(cfg, request, chat) != transportconfig.CacheLong {
		t.Error("the longer cache the setting asks was not asked")
	}
	if got := r.Caching(cfg, request, provider.Route{Mode: provider.ModeCodexResponses}, provider.Facts{Caching: provider.Yes}); got.On {
		t.Errorf("an API that takes no markers got %+v", got)
	}
}

// The reply's own cache counts teach whether the model caches, and markers taken out after a refusal no source explained are recorded as
// refused once the request without them is answered
func TestTheReplyTeachesCaching(t *testing.T) {
	cfg := &config.Config{}
	route := provider.Route{Provider: "vendor", Model: "model-a"}
	models := newKnown(provider.Facts{})
	known := Know(context.Background(), models, cfg, route, "")
	known.Marked = true
	known.Answered(&provider.Usage{Input: 100, CacheWrite: 4000})
	if models.learned["model-a"].Caching != provider.Yes {
		t.Errorf("a cache write taught %v", models.learned["model-a"].Caching)
	}
	models = newKnown(provider.Facts{})
	known = Know(context.Background(), models, cfg, route, "")
	known.Marked = true
	known.Answered(&provider.Usage{Input: 40000})
	if models.learned["model-a"].Caching != provider.No {
		t.Errorf("a large prompt cached nowhere taught %v", models.learned["model-a"].Caching)
	}
	models = newKnown(provider.Facts{})
	known = Know(context.Background(), models, cfg, route, "")
	known.Marked = true
	if !known.Taught(refused(400, map[string]any{"error": map[string]any{"message": "Invalid request."}}), map[string]any{}) {
		t.Fatal("a request that carried markers no source vouched for was not sent again without them")
	}
	if known.Facts.Sends(FieldCacheMarkers) || len(models.learned["model-a"].Refused) > 0 {
		t.Errorf("the markers were not taken out for the request alone: %v, recorded %v", known.Facts.Refused, models.learned)
	}
	known.Answered(&provider.Usage{Input: 10})
	if learned := models.learned["model-a"]; learned.Caching != provider.No || learned.Refused[FieldCacheMarkers] != provider.RemedyDrop {
		t.Errorf("the answer without markers recorded %+v", learned)
	}
}

// The waits of a request start from the kind-wide defaults and rise to what the profile observed of the model, and a ceiling the provider
// stated in a refusal caps the output over a larger one another source states
func TestTheWaitsFollowTheObservedPace(t *testing.T) {
	cfg := settings(t)
	view := cfg.View(providerconfig.Key).View("vendor")
	plain := Limits{Config: cfg, Settings: view, Model: "model-a"}
	slow := plain
	slow.Floor = models.Floor{FirstEvent: 9 * time.Minute, Silence: 7 * time.Minute}
	base, raised := plain.Stream(context.Background()), slow.Stream(context.Background())
	if base.Stale != streamStale || base.First > base.Stale {
		t.Errorf("an unobserved model waits %+v", base)
	}
	if raised.Stale != 7*time.Minute || raised.First != 9*time.Minute || raised.firstWait() != 9*time.Minute {
		t.Errorf("an observed slow model waits %+v", raised)
	}
	if got := slow.Call(context.Background(), "", 1); got < 9*time.Minute {
		t.Errorf("a request that isn't streamed waits %s for a model slow to answer", got)
	}
	models := newKnown(provider.Facts{MaxOutput: 128000})
	route := provider.Route{Provider: "vendor", Model: "model-a"}
	models.learned["model-a"] = provider.Facts{MaxOutput: 64000}
	known := Know(context.Background(), models, &config.Config{}, route, "")
	if known.Facts.MaxOutput != 64000 || known.OutputCap(0, 1000) != 64000 || known.OutputCap(200000, 0) != 64000 || known.OutputCap(500, 0) != 500 {
		t.Errorf("the output cap of a model whose refusal stated its ceiling is %d", known.Facts.MaxOutput)
	}
	if none := Know(context.Background(), newKnown(provider.Facts{}), &config.Config{}, route, ""); none.OutputCap(0, 128000) != 128000 {
		t.Error("a model no source sizes did not take the kind-wide default")
	}
}

// A refused flex tier is recorded for the model, so its next requests go at the usual tier
func TestARefusedFlexTierIsRecorded(t *testing.T) {
	models := newKnown(provider.Facts{})
	route := provider.Route{Provider: "vendor", Model: "model-a", Mode: provider.ModeChatCompletions}
	known := Know(context.Background(), models, &config.Config{}, route, "")
	request := &provider.Request{Model: "model-a", Extra: map[string]any{"service_tier": "flex", "user": "u-1"}}
	var slower Slower
	again, err := slower.Again(context.Background(), refused(400, map[string]any{"error": map[string]any{"message": "The flex tier is not " +
		"available for this model."}}), request, "The provider", known, nil)
	if err != nil || again == nil || !maps.Equal(again.Extra, map[string]any{"user": "u-1"}) || !slower.Refused() {
		t.Fatalf("the request went again as %+v, %v", again, err)
	}
	if got := models.learned["model-a"].Refused[provider.TierRefusal("flex")]; got != provider.RemedyDrop {
		t.Errorf("the refused tier recorded %q", got)
	}
	if !known.Facts.TierRefused(provider.ModeChatCompletions, "flex") {
		t.Error("the model's facts still ask the refused tier")
	}
}
