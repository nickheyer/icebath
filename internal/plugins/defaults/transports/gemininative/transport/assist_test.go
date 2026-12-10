package transport

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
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
		t.Errorf("the envelope is %v", envelope)
	}
	if _, kept := request["service_tier"]; kept {
		t.Error("a service tier went to Code Assist")
	}
	if request["systemInstruction"].(map[string]any)["role"] != "user" {
		t.Error("the system instruction is not the user's")
	}
	if level := request["generationConfig"].(map[string]any)["thinkingConfig"].(map[string]any)["thinkingLevel"]; level != "HIGH" {
		t.Errorf("the thinking level is %v", level)
	}
	again := enveloped(envelope, map[string]any{"continuationToken": "t"})
	if again["request"].(map[string]any)["continuationToken"] != "t" || envelope["request"].(map[string]any)["continuationToken"] != nil ||
		again["project"] != "proj-1" {
		t.Errorf("a continuation's envelope is %v", again)
	}
}

func TestACodeAssistEventIsUnwrapped(t *testing.T) {
	event := map[string]any{"response": map[string]any{"candidates": []any{}}, "traceId": "trace-9"}
	if got := unwrapped(event); got["responseId"] != "trace-9" || got["candidates"] == nil {
		t.Errorf("the event is %v", got)
	}
	if got := unwrapped(map[string]any{"candidates": []any{}}); got["candidates"] == nil {
		t.Errorf("an event with nothing to unwrap is %v", got)
	}
}

func refused(t *testing.T, status int, body string) *provider.APIError {
	t.Helper()
	return assistRefusal(&provider.APIError{StatusCode: status}, status, []byte(body))
}

func TestCodeAssistRefusalsAreReadForWhatToDo(t *testing.T) {
	quota := refused(t, 429, `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 539s.",
		"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXHAUSTED",
		"domain":"cloudcode-pa.googleapis.com","metadata":{"quotaResetDelay":"539.477544ms"}},
		{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"7200s"}]}}`)
	if quota.Kind != provider.ErrQuota || quota.RetryAfter != 2*time.Hour || quota.Reason != provider.ReasonBilling ||
		!strings.Contains(quota.Message, "quota for the model is used up until it resets at") {
		t.Errorf("a spent quota is %+v", quota)
	}
	short := refused(t, 429, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",
		"reason":"RATE_LIMIT_EXCEEDED"},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"30s"}]}}`)
	if short.Kind != provider.ErrRateLimit || short.RetryAfter != 30*time.Second {
		t.Errorf("a rate limit is %+v", short)
	}
	worded := refused(t, 429, `{"error":{"code":429,"message":"You have exhausted your capacity on this model. Your quota will reset after 3s.",
		"status":"RESOURCE_EXHAUSTED"}}`)
	if worded.Kind != provider.ErrRateLimit || worded.RetryAfter != 3*time.Second {
		t.Errorf("a short wait said in words is %+v", worded)
	}
	daily := refused(t, 429, `{"error":{"code":429,"message":"Quota exceeded","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure",
		"violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel"}]}]}}`)
	if daily.Kind != provider.ErrQuota {
		t.Errorf("a daily quota is %+v", daily)
	}
	capacity := refused(t, 429, `{"error":{"code":429,"details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"MODEL_CAPACITY_EXHAUSTED"}]}}`)
	if capacity.Kind != provider.ErrServer || capacity.Rotate == nil || *capacity.Rotate {
		t.Errorf("no room at Google is %+v", capacity)
	}
	verify := refused(t, 403, `{"error":{"code":403,"message":"Verify your account","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo",
		"reason":"VALIDATION_REQUIRED","domain":"cloudcode-pa.googleapis.com"},{"@type":"type.googleapis.com/google.rpc.Help",
		"links":[{"description":"Verify","url":"https://accounts.google.com/verify"}]}]}}`)
	if verify.Kind != provider.ErrAuth || verify.Rotate == nil || !*verify.Rotate || verify.Retry == nil || *verify.Retry ||
		!strings.Contains(verify.Message, "Open https://accounts.google.com/verify") {
		t.Errorf("an account to verify is %+v", verify)
	}
	suspended := refused(t, 403, `{"error":{"code":403,"message":"This service has been disabled in this account for violation of Terms of Service.",
		"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"TOS_VIOLATION",
		"metadata":{"appeal_url":"https://forms.gle/appeal"}}]}}`)
	if suspended.Kind != provider.ErrAuth || suspended.Rotate == nil || !*suspended.Rotate ||
		!strings.Contains(suspended.Message, "Google takes appeals at https://forms.gle/appeal") {
		t.Errorf("a suspended account is %+v", suspended)
	}
	if missing := refused(t, 404, `{"error":{"code":404,"message":"Requested entity was not found."}}`); missing.Kind != provider.ErrModelNotFound {
		t.Errorf("a model the plan doesn't serve is %+v", missing)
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
		t.Errorf("the thinking is %v", thought)
	}
	if call := parts[1].(map[string]any); call["thoughtSignature"] != nil || call["functionCall"] == nil {
		t.Errorf("the call is %v", call)
	}
	turns, _ = contents(messages, shape{})
	parts = turns[1]["parts"].([]any)
	if call := parts[0].(map[string]any); call["thoughtSignature"] != skipSignature {
		t.Errorf("a Gemini call is %v", call)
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
		delta := piece["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
		if extra, ok := delta["extra_content"].(map[string]any); ok {
			signature = extra["google"].(map[string]any)["thought_signature"].(string)
		}
		if calls, ok := delta["tool_calls"].([]any); ok {
			arguments = calls[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		}
	}
	if signature != "sig-2" {
		t.Errorf("the thinking's signature is %q", signature)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(arguments), &args); err != nil || !reflect.DeepEqual(args, map[string]any{}) {
		t.Errorf("the call's arguments are %q", arguments)
	}
}

func TestTheStrictSchemaIsSentForACodeAssistModelThatAsks(t *testing.T) {
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "f",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string", "minLength": 2}}}}}}
	decls := declarations(tools, cleaner(false, provider.Schemas{Strict: true}))
	decl := decls[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any)
	x := decl["parameters"].(map[string]any)["properties"].(map[string]any)["x"].(map[string]any)
	if x["minLength"] != nil || x["description"] != "(minLength: 2)" {
		t.Errorf("a strict parameter is %v", x)
	}
	decls = declarations(tools, cleaner(true, provider.Schemas{}))
	if decl := decls[0].(map[string]any)["functionDeclarations"].([]any)[0].(map[string]any); decl["parametersJsonSchema"] == nil {
		t.Errorf("Gemini's API got %v", decl)
	}
}

func TestAssistBaseNamesTheAPIVersion(t *testing.T) {
	for base, want := range map[string]string{"": "https://cloudcode-pa.googleapis.com/v1internal",
		"https://daily-cloudcode-pa.googleapis.com/": "https://daily-cloudcode-pa.googleapis.com/v1internal",
		"https://aicode.googleapis.com/v1alpha":      "https://aicode.googleapis.com/v1alpha"} {
		if got := provider.AssistBase(base); got != want {
			t.Errorf("the base of %q is %q, not %q", base, got, want)
		}
	}
}
