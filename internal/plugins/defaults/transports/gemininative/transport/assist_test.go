package transport

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
)

func TestACodeAssistRequestIsWrappedForTheAccountsProject(t *testing.T) {
	var shaped *provider.Call
	c := &client{route: provider.Route{Project: "proj-1"}, assist: &provider.Assist{Shape: func(call *provider.Call, envelope, request map[string]any) {
		shaped = call
		envelope["model"] = "wire-" + envelope["model"].(string)
		request["session_id"] = "s"
	}}}
	request := map[string]any{"contents": []any{}, "service_tier": "flex",
		"systemInstruction": map[string]any{"role": "system", "parts": []any{map[string]any{"text": "be brief"}}},
		"generationConfig":  map[string]any{"thinkingConfig": map[string]any{"thinkingLevel": "high", "includeThoughts": true}}}
	call := &provider.Call{Model: "m"}
	envelope := c.wrap(call, "m", request)
	if shaped != call || envelope["model"] != "wire-m" || envelope["project"] != "proj-1" || envelope["request"].(map[string]any)["session_id"] != "s" {
		t.Errorf("unexpected envelope: %v", envelope)
	}
	if _, kept := request["service_tier"]; kept {
		t.Error("service_tier was not stripped")
	}
	if request["systemInstruction"].(map[string]any)["role"] != "user" {
		t.Error("systemInstruction role was not set to user")
	}
	if level := request["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)["thinkingLevel"]; level != "HIGH" {
		t.Errorf("thinkingLevel = %v, want HIGH", level)
	}
	again := enveloped(envelope, map[string]any{"continuationToken": "t"})
	if again["request"].(map[string]any)["continuationToken"] != "t" || envelope["request"].(map[string]any)["continuationToken"] != nil ||
		again["project"] != "proj-1" {
		t.Errorf("unexpected continuation envelope: %v", again)
	}
}

func TestACodeAssistEventIsUnwrapped(t *testing.T) {
	event := map[string]any{"response": map[string]any{"candidates": []any{}}, "traceId": "trace-9"}
	if got := unwrapped(event); got["responseId"] != "trace-9" || got["candidates"] == nil {
		t.Errorf("unwrapped(nested) = %v", got)
	}
	if got := unwrapped(map[string]any{"candidates": []any{}}); got["candidates"] == nil {
		t.Errorf("unwrapped(flat) = %v", got)
	}
}

func refused(t *testing.T, status int, body string) *provider.APIError {
	t.Helper()
	return assistRefusal(&provider.APIError{StatusCode: status}, status, []byte(body), false)
}

func TestCodeAssistRefusalsAreReadForWhatToDo(t *testing.T) {
	quota := refused(t, 429, `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 539s.",
		"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED",
		"domain":"cloudcode-pa.googleapis.com","metadata":{"quotaResetDelay":"539.477544ms"}},
		{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"7200s"}]}}`)
	if quota.Kind != provider.ErrQuota || quota.RetryAfter != 2*time.Hour || quota.Reason != provider.ReasonBilling ||
		!strings.Contains(quota.Message, "quota for this model is exhausted until it resets at") {
		t.Errorf("exhausted quota error = %+v", quota)
	}
	short := refused(t, 429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",
		"reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}`)
	if short.Kind != provider.ErrRateLimit || short.RetryAfter != 30*time.Second {
		t.Errorf("rate limit error = %+v", short)
	}
	worded := refused(t, 429, `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 3s.",
		"status":"RESOURCE_EXHAUSTED"}}`)
	if worded.Kind != provider.ErrRateLimit || worded.RetryAfter != 3*time.Second {
		t.Errorf("short message wait error = %+v", worded)
	}
	daily := refused(t, 429, `{"error":{"code":429,"message":"Quota exceeded","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure",
		"violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel"}]}]}}`)
	if daily.Kind != provider.ErrQuota {
		t.Errorf("daily quota error = %+v", daily)
	}
	// Google refuses a system prompt with the same error, bare of a reason or a reset time, so only that one says what else to try.
	const hint = "under System prompt in /providers"
	bare := refused(t, 429, `{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`)
	if bare.Kind != provider.ErrQuota || !strings.Contains(bare.Message, "quota for this model is exhausted") || !strings.Contains(bare.Message, hint) {
		t.Errorf("bare exhausted error = %+v", bare)
	}
	for name, told := range map[string]*provider.APIError{"exhausted quota": quota, "daily quota": daily} {
		if strings.Contains(told.Message, hint) {
			t.Errorf("%s error points at the system prompt: %q", name, told.Message)
		}
	}
	// A service known to turn requests down over their system prompt answers that way with the bare error. It is no limit, so no
	// account is rotated out or counted as spent and the request is not sent again, while every error that does name a limit, to
	// the same service, is still read as that limit.
	picky := func(body string) *provider.APIError {
		t.Helper()
		return assistRefusal(&provider.APIError{StatusCode: 429}, 429, []byte(body), true)
	}
	turned := picky(`{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}`)
	if turned.Reason != provider.ReasonPolicyBlocked || turned.Kind != provider.ErrContentFilter || turned.Rotate == nil || *turned.Rotate ||
		turned.Retry == nil || *turned.Retry || !turned.Hints.Fallback || turned.Hints.Rotate || turned.Hints.Retry ||
		!strings.Contains(turned.Message, "This is not a quota") || !strings.Contains(turned.Message, hint) ||
		strings.Contains(turned.Message, "quota for this model is exhausted") {
		t.Errorf("bare exhausted error from a service that turns prompts down = %+v", turned)
	}
	for name, body := range map[string]string{
		"exhausted quota": `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 6h0m0s.",
			"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED",
			"metadata":{"quotaResetDelay":"6h0m0s"}}]}}`,
		"worded quota": `{"error":{"code":429,"message":"You have exhausted your capacity on this model.","status":"RESOURCE_EXHAUSTED"}}`,
		"daily quota": `{"error":{"code":429,"message":"Quota exceeded","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure",
			"violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel"}]}]}}`,
	} {
		if told := picky(body); told.Kind != provider.ErrQuota || strings.Contains(told.Message, "This is not a quota") {
			t.Errorf("%s error from a service that turns prompts down = %+v", name, told)
		}
	}
	limited := picky(`{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",
		"reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}`)
	if limited.Kind != provider.ErrRateLimit || limited.RetryAfter != 30*time.Second {
		t.Errorf("rate limit error from a service that turns prompts down = %+v", limited)
	}
	capacity := refused(t, 429, `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`)
	if capacity.Kind != provider.ErrServer || capacity.Rotate == nil || *capacity.Rotate {
		t.Errorf("capacity error = %+v", capacity)
	}
	shed := refused(t, 503, `{"error":{"code":503,"message":"model model-a is saturated, retry shortly: request shed: request timed out in queue",
		"status":"UNAVAILABLE","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"RATE_LIMIT_EXCEEDED",
		"metadata":{"quotaResetDelay":"18000s"}}]}}`)
	if shed.Kind != provider.ErrServer || shed.Reason != provider.ReasonOverloaded || shed.RetryAfter != 0 ||
		shed.Rotate == nil || *shed.Rotate || strings.Contains(shed.Message, "quota for this model is exhausted") {
		t.Errorf("saturated 503 error = %+v", shed)
	}
	verify := refused(t, 403, `{"error":{"code":403,"message":"Verify your account","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",
		"reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.Help",
		"links":[{"description":"Verify","url":"https://accounts.google.com/verify"}]}]}}`)
	if verify.Kind != provider.ErrAuth || verify.Rotate == nil || !*verify.Rotate || verify.Retry == nil || *verify.Retry ||
		!strings.Contains(verify.Message, "Open https://accounts.google.com/verify") {
		t.Errorf("verification error = %+v", verify)
	}
	suspended := refused(t, 403, `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.",
		"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION",
		"metadata":{"appeal_url":"https://forms.gle/appeal"}}]}}`)
	if suspended.Kind != provider.ErrAuth || suspended.Rotate == nil || !*suspended.Rotate ||
		!strings.Contains(suspended.Message, "Appeals: https://forms.gle/appeal") {
		t.Errorf("suspended error = %+v", suspended)
	}
	if missing := refused(t, 404, `{"error":{"code":404,"message":"Requested entity was not found."}}`); missing.Kind != provider.ErrModelNotFound {
		t.Errorf("404 error = %+v", missing)
	}
}

func TestAModelThatTakesItsThinkingBackGetsItWithItsSignature(t *testing.T) {
	messages := []any{
		map[string]any{"role": "user", "content": "hi"},
		map[string]any{"role": "assistant", "content": "", "reasoning_content": "let me look",
			"extra_content": map[string]any{"google": map[string]any{"thought_signature": "sig-1"}},
			"tool_calls":    []any{map[string]any{"id": "c1", "function": map[string]any{"name": "read", "arguments": `{"a":1}`}}}},
		map[string]any{"role": "tool", "tool_call_id": "c1", "content": "done"},
	}
	turns, _ := contents(messages, shape{thoughts: true})
	parts := turns[1]["parts"].([]any)
	thought := parts[0].(map[string]any)
	if thought["thought"] != true || thought["text"] != "let me look" || thought["thoughtSignature"] != "sig-1" {
		t.Errorf("unexpected thought part: %v", thought)
	}
	if call := parts[1].(map[string]any); call["thoughtSignature"] != nil || call["functionCall"] == nil {
		t.Errorf("unexpected call part: %v", call)
	}
	turns, _ = contents(messages, shape{})
	parts = turns[1]["parts"].([]any)
	if call := parts[0].(map[string]any); call["thoughtSignature"] != skipSignature {
		t.Errorf("expected skipSignature on call part, got %v", call)
	}
}

func TestARepliesThinkingSignatureAndPlaceholdersAreHandled(t *testing.T) {
	declared := schema.Strict(map[string]any{"type": "object"}, schema.Strictness{Placeholders: true})
	s := newSlots()
	s.thoughts = true
	s.placed = map[string]map[string]any{"ping": declared}
	event := map[string]any{"candidates": []any{map[string]any{"content": map[string]any{"parts": []any{
		map[string]any{"text": "thinking", "thought": true, "thoughtSignature": "sig-2"},
		map[string]any{"functionCall": map[string]any{"name": "ping", "args": map[string]any{"reason": "check"}}},
	}}}}}
	var signature, arguments string
	pieces, err := translate(event, "m", s)
	if err != nil {
		t.Fatal(err)
	}
	for _, piece := range pieces {
		if piece.Body != nil {
			delta := piece.Body["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
			if extra, ok := delta["extra_content"].(map[string]any); ok {
				signature = extra["google"].(map[string]any)["thought_signature"].(string)
			}
		}
		if len(piece.ToolCalls) > 0 {
			arguments = piece.ToolCalls[0].Arguments
		}
	}
	if signature != "sig-2" {
		t.Errorf("thought signature = %q, want sig-2", signature)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil || !reflect.DeepEqual(args, map[string]any{}) {
		t.Errorf("call arguments = %q, want {}", arguments)
	}
}

func TestTheStrictSchemaIsSentForACodeAssistModelThatAsks(t *testing.T) {
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "f",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string", "minLength": 2}}}}}}
	decls := declarations(tools, cleaner(false, provider.Schemas{Strict: true}))
	decl := decls[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	x := decl["parameters"].(map[string]any)["properties"].(map[string]any)["x"].(map[string]any)
	if x["minLength"] != nil || x["description"] != "(minLength: 2)" {
		t.Errorf("unexpected strict parameter: %v", x)
	}
	decls = declarations(tools, cleaner(true, provider.Schemas{}))
	if decl := decls[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any); decl["parametersJsonSchema"] == nil {
		t.Errorf("expected parametersJsonSchema for Gemini API, got %v", decl)
	}
}
