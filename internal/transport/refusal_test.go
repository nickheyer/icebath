package transport

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	transportconfig "github.com/lotekrelay/icebath/v2/internal/transport/config"
)

// knownHost is an in-memory Knower stub for refusal and timeout tests.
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

// settings creates a temporary config profile with transport settings registered.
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

// refused constructs an APIError fixture from an HTTP status and error payload.
func refused(status int, body map[string]any) *provider.APIError {
	message := scalar(errorObject(body)["message"])
	if message == "" {
		message = scalar(body["message"])
	}
	return &provider.APIError{Provider: "vendor", Model: "model-a", StatusCode: status, Message: message, Body: body, Code: errorCode(body),
		Kind: provider.ErrInvalidRequest}
}

// Provider refusals map to structured lessons across parameter renames, enums, defaults, tool IDs, schemas, and nested fields.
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
		{"parameter rename", 400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'max_tokens' is " +
			"not supported with this model. Use 'max_completion_tokens' instead.", "type": "invalid_request_error", "param": "max_tokens",
			"code": "unsupported_parameter"}},
			map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 100},
			Lesson{Field: "max_tokens", Remedy: provider.Rename("max_completion_tokens")}},
		{"unsupported reasoning.effort value", 400, map[string]any{"error": map[string]any{"message": "Unsupported value: 'reasoning.effort' " +
			"does not support 'minimal' with this model. Supported values are: 'low', 'medium', and 'high'.", "type": "invalid_request_error",
			"param": "reasoning.effort", "code": "unsupported_value"}},
			map[string]any{"model": "model-a", "input": []any{}, "reasoning": map[string]any{"effort": "minimal", "summary": "auto"}},
			Lesson{Field: provider.FieldReasoningObjectEffort, Remedy: provider.OneOf("low", "medium", "high")}},
		{"default-only sampling parameter", 400, map[string]any{"error": map[string]any{"message": "Unsupported value: 'temperature' does " +
			"not support 0.2 with this model. Only the default (1) value is supported.", "param": "temperature", "code": "unsupported_value"}},
			map[string]any{"model": "model-a", "messages": []any{}, "temperature": 0.2},
			Lesson{Field: provider.FieldTemperature, Remedy: provider.UseValue(1.0)}},
		{"unsupported reasoning drops parent object", 400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'reasoning.effort' " +
			"is not supported with this model.", "param": "reasoning.effort", "code": "unsupported_parameter"}},
			map[string]any{"model": "model-a", "input": []any{}, "reasoning": map[string]any{"effort": "medium"}},
			Lesson{Field: provider.FieldReasoning, Remedy: provider.RemedyDrop}},
		{"tool call ID length and charset", 400, map[string]any{"object": "error", "message": "Tool call id was call_0123456789abcdef but " +
			"must be a-z, A-Z, 0-9, with a length of 9.", "type": "invalid_request_error"},
			map[string]any{"model": "vendor/model-b", "messages": []any{assistant, map[string]any{"role": "tool",
				"tool_call_id": "call_0123456789abcdef", "content": "found"}}},
			Lesson{Field: FieldToolCallIDs, Remedy: provider.UseValue(9)}},
		{"missing reasoning_content echo", 400, map[string]any{"error": map[string]any{"message": "Missing `reasoning_content` " +
			"field in the assistant message at message index 1.", "type": "invalid_request_error"}},
			map[string]any{"model": "model-a", "messages": []any{map[string]any{"role": "user", "content": "hi"}, assistant}},
			Lesson{Field: EchoField("reasoning_content"), Remedy: provider.RemedyOn}},
		{"unsupported instruction role", 400, map[string]any{"error": map[string]any{"message": "Unsupported value: " +
			"'messages[0].role' does not support 'system' with this model.", "param": "messages[0].role", "code": "unsupported_value"}},
			map[string]any{"model": "model-a", "messages": []any{map[string]any{"role": "system", "content": "Be brief."},
				map[string]any{"role": "user", "content": "hi"}}},
			Lesson{Field: provider.RoleField("system"), Remedy: provider.RemedyDrop}},
		{"unsupported schema keyword", 400, map[string]any{"error": map[string]any{"message": "Invalid schema for function 'search': 'anyOf' is " +
			"not supported.", "type": "invalid_request_error"}},
			map[string]any{"model": "model-a", "messages": []any{}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{
				"name": "search", "parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"anyOf": []any{
					map[string]any{"type": "string"}, map[string]any{"type": "null"}}}}}}}}},
			Lesson{Field: FieldToolSchema, Remedy: provider.RemedyOff}},
		{"unsupported cache markers", 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
			"message": "messages.0.content.0.cache_control: Extra inputs are not permitted"}},
			map[string]any{"model": "model-a", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text",
				"text": "hi", "cache_control": map[string]any{"type": "ephemeral"}}}}}},
			Lesson{Field: FieldCacheMarkers, Remedy: provider.RemedyDrop}},
		{"max output tokens ceiling", 400, map[string]any{"type": "error", "error": map[string]any{"type": "invalid_request_error",
			"message": "max_tokens: 128000 > 64000, which is the maximum allowed number of output tokens for model-a"}},
			map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 128000},
			Lesson{MaxOutput: 64000}},
		{"unsupported service tier", 400, map[string]any{"error": map[string]any{"message": "The service_tier 'priority' is not " +
			"available for this model.", "type": "invalid_request_error"}},
			map[string]any{"model": "model-a", "messages": []any{}, "service_tier": "priority"},
			Lesson{Field: provider.TierRefusal("priority"), Remedy: provider.RemedyDrop}},
		{"nested list field with mixed case", 400, map[string]any{"error": map[string]any{"code": 400.0, "message": "Invalid JSON " +
			"payload received. Unknown name \"id\" at 'contents[1].parts[0].function_call': Cannot find field.", "status": "INVALID_ARGUMENT"}},
			map[string]any{"contents": []any{map[string]any{"role": "user", "parts": []any{map[string]any{"text": "hi"}}},
				map[string]any{"role": "model", "parts": []any{map[string]any{"functionCall": map[string]any{"name": "search", "id": "c1",
					"args": map[string]any{}}}}}}},
			Lesson{Field: "contents.parts.functionCall.id", Remedy: provider.RemedyDrop}},
		{"validation loc path", 422, map[string]any{"detail": []any{map[string]any{"type": "extra_forbidden",
			"loc": []any{"body", "stream_options"}, "msg": "Extra inputs are not permitted", "input": map[string]any{}}}},
			map[string]any{"model": "model-a", "messages": []any{}, "stream_options": map[string]any{"include_usage": true}},
			Lesson{Field: "stream_options", Remedy: provider.RemedyDrop}},
		{"nested field matched via BFS", 400, map[string]any{"message": "The request was refused: extraneous key [temperature] " +
			"is not permitted"},
			map[string]any{"messages": []any{}, "inferenceConfig": map[string]any{"temperature": 0.7, "maxTokens": 100}},
			Lesson{Field: "inferenceConfig.temperature", Remedy: provider.RemedyDrop}},
		{"tools unsupported", 400, map[string]any{"message": "This model doesn't support tool use."},
			map[string]any{"messages": []any{}, "toolConfig": map[string]any{"tools": []any{map[string]any{"toolSpec": map[string]any{
				"name": "search"}}}}},
			Lesson{NoTools: true}},
	}
	for _, c := range cases {
		lessons := Lessons(refused(c.status, c.body), c.sent, provider.Facts{ID: "model-a"})
		if len(lessons) != 1 || lessons[0] != c.want {
			t.Errorf("%s: got %v, want %v", c.name, lessons, c.want)
		}
	}
	// Refusals naming unsent or essential fields do not produce lessons.
	for name, body := range map[string]map[string]any{
		"unsent field": {"error": map[string]any{"message": "Unsupported parameter: 'logprobs' is not supported with this model.",
			"param": "logprobs", "code": "unsupported_parameter"}},
		"essential messages field": {"error": map[string]any{"message": "Unsupported parameter: 'messages'.", "param": "messages",
			"code": "unsupported_parameter"}},
	} {
		if lessons := Lessons(refused(400, body), map[string]any{"model": "model-a", "messages": []any{}}, provider.Facts{}); len(lessons) > 0 {
			t.Errorf("%s unexpectedly taught %v", name, lessons)
		}
	}
}

// Taught records new refusal lessons on the model, applies them to future requests,
// and ignores already-known lessons, rate limits, and transport errors.
func TestARefusalChangesTheRequestAndIsRecorded(t *testing.T) {
	models := newKnown(provider.Facts{})
	route := provider.Route{Provider: "vendor", Model: "model-a", Mode: provider.ModeChatCompletions}
	cfg := &config.Config{}
	known := Know(context.Background(), models, cfg, route, "")
	sent := map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 100}
	failure := refused(400, map[string]any{"error": map[string]any{"message": "Unsupported parameter: 'max_tokens' is not supported with " +
		"this model. Use 'max_completion_tokens' instead.", "param": "max_tokens", "code": "unsupported_parameter"}})
	if !known.Taught(failure, sent) {
		t.Fatal("expected Taught to return true")
	}
	if got := models.learned["model-a"].Refused["max_tokens"]; got != provider.Rename("max_completion_tokens") {
		t.Errorf("recorded remedy = %q", got)
	}
	rebuilt := known.Facts.ApplyRefused(map[string]any{"model": "model-a", "messages": []any{}, "max_tokens": 100})
	if want := map[string]any{"model": "model-a", "messages": []any{}, "max_completion_tokens": 100}; !reflect.DeepEqual(rebuilt, want) {
		t.Errorf("ApplyRefused = %v, want %v", rebuilt, want)
	}
	if next := Know(context.Background(), models, cfg, route, ""); next.Facts.Refused["max_tokens"] == "" {
		t.Error("subsequent Know call did not load recorded lesson")
	}
	if known.Taught(failure, sent) {
		t.Error("already-known lesson should not trigger retry")
	}
	if known.Taught(&provider.APIError{StatusCode: 429, Message: "Slow down.", Kind: provider.ErrRateLimit}, sent) {
		t.Error("rate limit error should not teach a lesson")
	}
	if known.Taught(errors.New("connection reset"), sent) {
		t.Error("transport error should not teach a lesson")
	}
}

// Roles renames or folds rejected message roles into the first user message without mutating input.
func TestARoleRefusedIsFoldedOrRenamed(t *testing.T) {
	messages := []map[string]any{{"role": "system", "content": "Be brief."}, {"role": "user", "content": "hi"}}
	var folded provider.Facts
	folded.Refuse(provider.RoleField("system"), provider.RemedyDrop)
	if got, want := Roles(messages, folded), []map[string]any{{"role": "user", "content": "Be brief.\n\nhi"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("folded Roles = %v, want %v", got, want)
	}
	var renamed provider.Facts
	renamed.Refuse(provider.RoleField("system"), provider.UseValue("developer"))
	if got := Roles(messages, renamed); got[0]["role"] != "developer" || messages[0]["role"] != "system" {
		t.Errorf("renamed Roles = %v, input = %v", got, messages)
	}
	if got := Roles(messages, provider.Facts{}); !reflect.DeepEqual(got, messages) {
		t.Errorf("unmodified Roles = %v", got)
	}
}

// Caching follows known model support, API mode defaults, local-host exclusions, marker refusals, and TTL clamping.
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
		{"unknown caching on Anthropic Messages", anthropic, provider.Facts{}, true, true, transportconfig.CacheLong},
		{"unknown caching on Chat Completions", chat, provider.Facts{}, true, false, transportconfig.CacheLong},
		{"unknown caching on local server", local, provider.Facts{}, false, false, transportconfig.CacheLong},
		{"known caching on local server", local, provider.Facts{Caching: provider.Yes}, true, false, transportconfig.CacheLong},
		{"caching explicitly disabled", chat, provider.Facts{Caching: provider.No}, false, false, transportconfig.CacheLong},
		{"rejected cache markers", anthropic, refusedMarkers, false, false, ""},
		{"rejected long TTL falls back to 5m", anthropic, refusedTTL, true, true, transportconfig.CacheShort},
	}
	for _, c := range cases {
		got := r.Caching(cfg, request, c.route, c.facts)
		if got.On != c.on || got.On && got.Native != c.native || c.ttl != "" && got.TTL != c.ttl {
			t.Errorf("%s: Caching = %+v", c.name, got)
		}
	}
	if (*Registry)(nil).CacheTime(cfg, request, chat) != transportconfig.CacheLong {
		t.Error("nil Registry CacheTime did not preserve 1h TTL")
	}
	if got := r.Caching(cfg, request, provider.Route{Mode: provider.ModeCodexResponses}, provider.Facts{Caching: provider.Yes}); got.On {
		t.Errorf("unsupported API mode enabled caching: %+v", got)
	}
}

// Response cache usage counts and unmarked retry successes update learned model caching facts.
func TestTheReplyTeachesCaching(t *testing.T) {
	cfg := &config.Config{}
	route := provider.Route{Provider: "vendor", Model: "model-a"}
	models := newKnown(provider.Facts{})
	known := Know(context.Background(), models, cfg, route, "")
	known.Marked = true
	known.Answered(&provider.Usage{Input: 100, CacheWrite: 4000})
	if models.learned["model-a"].Caching != provider.Yes {
		t.Errorf("cache write yielded Caching=%v", models.learned["model-a"].Caching)
	}
	models = newKnown(provider.Facts{})
	known = Know(context.Background(), models, cfg, route, "")
	known.Marked = true
	known.Answered(&provider.Usage{Input: 40000})
	if models.learned["model-a"].Caching != provider.No {
		t.Errorf("uncached large prompt yielded Caching=%v", models.learned["model-a"].Caching)
	}
	models = newKnown(provider.Facts{})
	known = Know(context.Background(), models, cfg, route, "")
	known.Marked = true
	if !known.Taught(refused(400, map[string]any{"error": map[string]any{"message": "Invalid request."}}), map[string]any{}) {
		t.Fatal("expected unmarked retry for speculative cache markers")
	}
	if known.Facts.Sends(FieldCacheMarkers) || len(models.learned["model-a"].Refused) > 0 {
		t.Errorf("speculative marker removal should stay request-local until response succeeds: %v, %v", known.Facts.Refused, models.learned)
	}
	known.Answered(&provider.Usage{Input: 10})
	if learned := models.learned["model-a"]; learned.Caching != provider.No || learned.Refused[FieldCacheMarkers] != provider.RemedyDrop {
		t.Errorf("unexpected learned caching after unmarked success: %+v", learned)
	}
}

// Limits scale to observed latency floors, and learned output caps override larger catalog limits.
func TestTheWaitsFollowTheObservedPace(t *testing.T) {
	cfg := settings(t)
	view := cfg.View(providerconfig.Key).View("vendor")
	plain := Limits{Config: cfg, Settings: view, Model: "model-a"}
	slow := plain
	slow.Floor = models.Floor{FirstEvent: 9 * time.Minute, Silence: 7 * time.Minute}
	base, raised := plain.Stream(context.Background()), slow.Stream(context.Background())
	if base.Stale != streamStale || base.First > base.Stale {
		t.Errorf("default stream timeouts = %+v", base)
	}
	if raised.Stale != 7*time.Minute || raised.First != 9*time.Minute || raised.firstWait() != 9*time.Minute {
		t.Errorf("observed floor stream timeouts = %+v", raised)
	}
	if got := slow.Call(context.Background(), "", 1); got < 9*time.Minute {
		t.Errorf("Call timeout = %s, want >= 9m", got)
	}
	models := newKnown(provider.Facts{MaxOutput: 128000})
	route := provider.Route{Provider: "vendor", Model: "model-a"}
	models.learned["model-a"] = provider.Facts{MaxOutput: 64000}
	known := Know(context.Background(), models, &config.Config{}, route, "")
	if known.Facts.MaxOutput != 64000 || known.OutputCap(0, 1000) != 64000 || known.OutputCap(200000, 0) != 64000 || known.OutputCap(500, 0) != 500 {
		t.Errorf("learned MaxOutput = %d, want 64000", known.Facts.MaxOutput)
	}
	if none := Know(context.Background(), newKnown(provider.Facts{}), &config.Config{}, route, ""); none.OutputCap(0, 128000) != 128000 {
		t.Error("OutputCap did not fall back to default")
	}
}

// Rejected flex tiers are persisted on the model so subsequent requests use the standard tier.
func TestARefusedFlexTierIsRecorded(t *testing.T) {
	models := newKnown(provider.Facts{})
	route := provider.Route{Provider: "vendor", Model: "model-a", Mode: provider.ModeChatCompletions}
	known := Know(context.Background(), models, &config.Config{}, route, "")
	request := &provider.Request{Model: "model-a", Extra: map[string]any{"service_tier": "flex", "user": "u-1"}}
	var slower Slower
	again, err := slower.Again(context.Background(), refused(400, map[string]any{"error": map[string]any{"message": "The flex tier is not " +
		"available for this model."}}), request, "The provider", known, nil)
	if err != nil || again == nil || !maps.Equal(again.Extra, map[string]any{"user": "u-1"}) || !slower.Refused() {
		t.Fatalf("Again = (%+v, %v)", again, err)
	}
	if got := models.learned["model-a"].Refused[provider.TierRefusal("flex")]; got != provider.RemedyDrop {
		t.Errorf("recorded tier remedy = %q", got)
	}
	if !known.Facts.TierRefused(provider.ModeChatCompletions, "flex") {
		t.Error("model facts still request refused flex tier")
	}
}

// Disabled stream_read_timeout resolves to Forever without aborting streams, and bare data: SSE frames remain non-empty.
func TestZeroStreamReadTimeoutAndBareDataFrames(t *testing.T) {
	cfg := settings(t)
	if err := cfg.Set(transportconfig.StreamReadTimeout, time.Duration(0)); err != nil {
		t.Fatalf("set stream_read_timeout: %v", err)
	}
	limits := Limits{Config: cfg, Settings: cfg.View(providerconfig.Key).View("vendor"), Model: "model-a"}
	resolved := limits.Stream(context.Background())
	if resolved.Read != Forever {
		t.Fatalf("StreamReadTimeout=0 resolved Read=%s, want Forever", resolved.Read)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	watch := &Watch{Timeouts: resolved, Model: "model-a"}
	stop := watch.Headers(cancel)
	time.Sleep(10 * time.Millisecond)
	stop()
	if ctx.Err() != nil {
		t.Fatalf("Headers canceled request when StreamReadTimeout=0: %v", ctx.Err())
	}
	frames := ParseEvents(": keepalive\n\ndata:\n\n")
	if len(frames) != 2 || !frames[0].Empty() || frames[1].Empty() || !frames[1].HasData || frames[1].Data != "" {
		t.Fatalf("unexpected parsed SSE frames: %+v, %+v", frames[0], frames[1])
	}
}

type prepareSpec struct{ spec provider.Spec }

func (p prepareSpec) Specs() []provider.Spec { return []provider.Spec{p.spec} }

type preparedWire struct {
	mode     provider.APIMode
	accounts []string
}

func (w *preparedWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{w.mode: func(route provider.Route) (provider.Client, error) {
		return &preparedClient{wire: w, route: route}, nil
	}}
}

type preparedClient struct {
	wire  *preparedWire
	route provider.Route
}

func (c *preparedClient) Route() provider.Route { return c.route }

func (c *preparedClient) Stream(context.Context, *provider.Request, provider.StreamFunc) (*provider.Response, error) {
	c.wire.accounts = append(c.wire.accounts, c.route.Account)
	if c.route.Account == "first" {
		return nil, &provider.APIError{Provider: c.route.Provider, StatusCode: http.StatusUnauthorized, Kind: provider.ErrAuth,
			Message: "Credentials expired."}
	}
	return &provider.Response{FinishReason: "stop"}, nil
}

// Recovering to another account re-applies the spec's Prepare wrapper on the replacement client.
func TestRecoveredClientRunsPrepare(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	tr := New(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	var preparedAccounts []string
	providers := &provider.Registry{}
	providers.Register(prepareSpec{spec: provider.Spec{
		Name: "local-acme",
		Prepare: func(_ context.Context, _ *config.Config, route provider.Route, _ *provider.Request, _ provider.StreamFunc) (provider.Route, error) {
			preparedAccounts = append(preparedAccounts, route.Account)
			return route, nil
		},
	}})
	tr.Describe(providers)
	wire := &preparedWire{mode: "local-test"}
	tr.Register(wire)

	rotated := false
	route := provider.Route{Provider: "local-acme", Spec: "local-acme", Account: "first", Model: "model-a", Mode: "local-test"}
	route.Keeper = &provider.Keeper{Recover: func(context.Context, *provider.APIError) (provider.Route, bool) {
		if rotated {
			return provider.Route{}, false
		}
		rotated = true
		next := route
		next.Account = "second"
		return next, true
	}}

	client, err := tr.Client(route)
	if err != nil {
		t.Fatalf("Client: %v", err)
	}
	resp, err := client.Stream(context.Background(), &provider.Request{Model: "model-a"}, nil)
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if resp.FinishReason != "stop" {
		t.Fatalf("FinishReason = %q, want stop", resp.FinishReason)
	}
	if !slices.Equal(preparedAccounts, []string{"first", "second"}) {
		t.Fatalf("Prepare ran for %v, want [first second]", preparedAccounts)
	}
	if !slices.Equal(wire.accounts, []string{"first", "second"}) {
		t.Fatalf("Stream ran for %v, want [first second]", wire.accounts)
	}
}

// The wait notice names its phase and how long the provider has been silent, and the reconnect it is near.
func TestTheWaitNoticeNamesItsPhase(t *testing.T) {
	t.Parallel()
	got := WaitText("model-a", 5*time.Second, "first_event", nil)
	if want := "Waiting for model-a, 5 seconds with no response yet."; got != want {
		t.Errorf("WaitText = %q, want %q", got, want)
	}
	got = WaitText("model-a", 2*time.Minute, "post_chunk", &Deadline{Label: "stream stale", Remaining: 10 * time.Second})
	if want := "Still waiting for model-a, 2 minutes since last output. Reconnecting in 10 seconds."; got != want {
		t.Errorf("WaitText near its deadline = %q, want %q", got, want)
	}
}

// Credential, secret-named, and client-managed headers are withheld, and Visible keeps only the rest.
func TestCredentialHeadersAreWithheld(t *testing.T) {
	t.Parallel()
	names := map[string]bool{"Authorization": true, "Cookie": true, "Host": true, "X-Session-Token": true, "Content-Type": false}
	for name, want := range names {
		if got := Withheld(name); got != want {
			t.Errorf("Withheld(%q) = %v, want %v", name, got, want)
		}
	}
	header := http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer k"}, "Accept-Encoding": {"gzip"}}
	if got, want := Visible(header), map[string]string{"Content-Type": "application/json"}; !maps.Equal(got, want) {
		t.Errorf("Visible = %v, want %v", got, want)
	}
}
