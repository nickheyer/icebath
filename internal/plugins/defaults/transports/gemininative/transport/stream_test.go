package transport

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/transport/chat"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// assisted registers a mock Code Assist provider spec.
type assisted struct{ spec provider.Spec }

func (a assisted) Specs() []provider.Spec { return []provider.Spec{a.spec} }

// assistClient constructs a test Gemini client configured with a mock Code Assist spec.
func assistClient(t *testing.T, spec provider.Spec, own map[string]any) (provider.Client, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	providers := provider.New(cfg)
	providers.Register(assisted{spec: spec})
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	if _, err := providers.Add(settings, spec.Name, "assist", "Assist", ""); err != nil {
		t.Fatal(err)
	}
	for key, value := range own {
		if err := settings.Set("providers.assist."+key, value); err != nil {
			t.Fatal(err)
		}
	}
	// Pre-populate context window so model discovery does not hit the network.
	if err := settings.Set(modelsconfig.Overrides, map[string]any{"assist": map[string]any{modelsconfig.EveryModel: map[string]any{
		modelsconfig.OverrideContext: 128000}}}); err != nil {
		t.Fatal(err)
	}
	wires := transport.New(settings)
	catalog := models.New(settings, &providers.Registry)
	r := &registrant{builder: chat.NewBuilder(&wires.Registry, settings, &providers.Registry, catalog), providers: &providers.Registry}
	route := provider.Route{Provider: "assist", Spec: spec.Name, Model: "asked-model", BaseURL: spec.BaseURL, APIKey: "token-1",
		Project: "proj-1", Headers: spec.Headers, Mode: provider.ModeGeminiNative, Auth: provider.AuthOAuth, Resolved: &spec}
	made, err := r.Factories()[provider.ModeGeminiNative](route)
	if err != nil {
		t.Fatal(err)
	}
	return made, settings
}

func TestACodeAssistTurnStreamsInItsEnvelopeAcrossItsContinuations(t *testing.T) {
	var mu sync.Mutex
	var sent, counted []map[string]any
	var paths, bearers []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(data, &body)
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/v1internal:countTokens" {
			counted = append(counted, body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"totalTokens":5}`)
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1internal:streamGenerateContent" {
			http.NotFound(w, r)
			return
		}
		sent = append(sent, body)
		paths = append(paths, r.URL.RequestURI())
		bearers = append(bearers, r.Header.Get("Authorization"))
		first := len(sent) == 1
		w.Header().Set("Content-Type", "text/event-stream")
		if first {
			fmt.Fprint(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"Hel"}]},"finishReason":"CONTINUATION",`+
				`"continuationToken":"tok-1"}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1}},"traceId":"t-1"}`+"\n\n")
			return
		}
		fmt.Fprint(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"lo"}]},"finishReason":"STOP"}],`+
			`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":2,"totalTokenCount":12}},"traceId":"t-2"}`+"\n\n")
	}))
	defer server.Close()
	spec := provider.Spec{Name: "test-assist", DisplayName: "Test Assist", BaseURL: server.URL, Mode: provider.ModeGeminiNative,
		Auth: provider.AuthOAuth, Assist: &provider.Assist{Shape: func(call *provider.Call, envelope, request map[string]any) {
			envelope["model"] = "wire-model"
			request["session_id"] = call.SessionID
		}}}
	made, settings := assistClient(t, spec, nil)

	response, err := made.Stream(context.Background(), &provider.Request{Config: settings, Model: "asked-model", SessionID: "session-7",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_SYSTEM, Text: "Be brief."}, {Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}},
		func(provider.StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got := response.Message.GetText(); got != "Hello" {
		t.Errorf("response text = %q, want Hello", got)
	}
	if len(sent) != 2 {
		t.Fatalf("sent %d requests, want 2", len(sent))
	}
	for i, path := range paths {
		if path != "/v1internal:streamGenerateContent?alt=sse" || bearers[i] != "Bearer token-1" {
			t.Errorf("request %d went to %s with %q", i, path, bearers[i])
		}
	}
	first, second := sent[0], sent[1]
	request, _ := first["request"].(map[string]any)
	system, _ := request["systemInstruction"].(map[string]any)
	if first["project"] != "proj-1" || first["model"] != "wire-model" || request["session_id"] != "session-7" || system["role"] != "user" ||
		request["continuationToken"] != nil {
		t.Errorf("unexpected first request: %v", first)
	}
	again, _ := second["request"].(map[string]any)
	if second["project"] != "proj-1" || second["model"] != "wire-model" || again["continuationToken"] != "tok-1" || second["continuationToken"] != nil {
		t.Errorf("unexpected continuation request: %v", second)
	}
	// Verify Count hits Code Assist's countTokens endpoint with the wrapped model.
	tokens, err := made.(*client).Count(context.Background(), &provider.Request{Config: settings, Model: "asked-model",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}})
	if err != nil || tokens != 5 || len(counted) == 0 {
		t.Fatalf("Count = (%d, %v) after %d calls, want (5, nil)", tokens, err, len(counted))
	}
	last, _ := counted[len(counted)-1]["request"].(map[string]any)
	if last["model"] != "models/wire-model" || last["contents"] == nil || last["project"] != nil || last["generationConfig"] != nil {
		t.Errorf("unexpected count request: %v", counted[len(counted)-1])
	}
}

func TestAPlainCodeAssistTurnGoesAsItsProgramsOwnClientSendsIt(t *testing.T) {
	var mu sync.Mutex
	var proto, alpn string
	var header http.Header
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1internal:streamGenerateContent" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		proto, alpn, header = r.Proto, r.TLS.NegotiatedProtocol, r.Header.Clone()
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}]}}`+"\n\n")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	certificate := filepath.Join(t.TempDir(), "server.pem")
	if err := os.WriteFile(certificate, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := provider.Spec{Name: "plain-assist", DisplayName: "Plain Assist", BaseURL: server.URL, Mode: provider.ModeGeminiNative,
		Auth: provider.AuthOAuth, Headers: map[string]string{"User-Agent": "antigravity/hub/2.37.0 (test)"}, Assist: &provider.Assist{Plain: true}}
	made, settings := assistClient(t, spec, map[string]any{providerconfig.CACert: certificate})
	response, err := made.Stream(context.Background(), &provider.Request{Config: settings, Model: "asked-model",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}}, func(provider.StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if response.Message.GetText() != "ok" {
		t.Errorf("response text = %q, want ok", response.Message.GetText())
	}
	if proto != "HTTP/1.1" || alpn != "" {
		t.Errorf("protocol = %s (alpn %q), want HTTP/1.1 with empty alpn", proto, alpn)
	}
	if header.Get("Accept") != "" || header.Get("X-Goog-Api-Client") != "" || header.Get("User-Agent") != "antigravity/hub/2.37.0 (test)" ||
		header.Get("Authorization") != "Bearer token-1" || header.Get("Content-Type") != "application/json" {
		t.Errorf("unexpected headers: %v", header)
	}
}

func nativeStreamResponse(t *testing.T, frames ...string) *provider.Response {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range frames {
			fmt.Fprintf(w, "data: %s\n\n", frame)
		}
	}))
	defer server.Close()
	spec := provider.Spec{Name: "test-assist", DisplayName: "Test Assist", BaseURL: server.URL, Mode: provider.ModeGeminiNative,
		Auth: provider.AuthOAuth, Assist: &provider.Assist{}}
	made, settings := assistClient(t, spec, nil)
	response, err := made.Stream(context.Background(), &provider.Request{Config: settings, Model: "model-a",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Go"}}}, func(provider.StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return response
}

func TestProgressiveFunctionCallAssemblesPartialArgsAcrossFrames(t *testing.T) {
	response := nativeStreamResponse(t,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"write_note","partialArgs":[`+
			`{"jsonPath":"$.path","stringValue":"notes.txt"},`+
			`{"jsonPath":"$.body","stringValue":"Hel","willContinue":true}`+
			`],"willContinue":true}}]}}]}}`,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[`+
			`{"jsonPath":"$.body","stringValue":"lo ","willContinue":true},`+
			`{"jsonPath":"$.meta.tags[0]","stringValue":"alpha"}`+
			`],"willContinue":true}}]}}]}}`,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[`+
			`{"jsonPath":"$.body","stringValue":"world","willContinue":false},`+
			`{"jsonPath":"$.meta.count","numberValue":3},`+
			`{"jsonPath":"$.meta.pinned","boolValue":true},`+
			`{"jsonPath":"$.meta.note","nullValue":"NULL_VALUE"}`+
			`],"willContinue":false}}]},"finishReason":"STOP"}]}}`,
	)
	if response.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q, want tool_calls", response.FinishReason)
	}
	calls := response.Message.GetToolCalls()
	if len(calls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(calls))
	}
	if calls[0].GetName() != "write_note" {
		t.Fatalf("tool name = %q, want write_note", calls[0].GetName())
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(calls[0].GetArguments()), &got); err != nil {
		t.Fatalf("unmarshal arguments %q: %v", calls[0].GetArguments(), err)
	}
	want := map[string]any{
		"path": "notes.txt",
		"body": "Hello world",
		"meta": map[string]any{
			"tags":   []any{"alpha"},
			"count":  float64(3),
			"pinned": true,
			"note":   nil,
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("assembled arguments = %#v, want %#v", got, want)
	}
}

func TestOpenProgressiveCallOrMaxTokensReportsLength(t *testing.T) {
	openAtMax := nativeStreamResponse(t,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"write_note","partialArgs":[`+
			`{"jsonPath":"$.body","stringValue":"cut off","willContinue":true}],"willContinue":true}}]},"finishReason":"MAX_TOKENS"}]}}`,
	)
	if openAtMax.FinishReason != "length" {
		t.Errorf("open progressive call at MAX_TOKENS FinishReason = %q, want length", openAtMax.FinishReason)
	}

	completeAtMax := nativeStreamResponse(t,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]},`+
			`"finishReason":"MAX_TOKENS"}]}}`,
	)
	if completeAtMax.FinishReason != "length" {
		t.Errorf("completed call at MAX_TOKENS FinishReason = %q, want length", completeAtMax.FinishReason)
	}
}

func TestTwoNonProgressiveCallsWithSameNameKeepSeparateSlots(t *testing.T) {
	response := nativeStreamResponse(t,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"a.go"}}}]}}]}}`,
		`{"response":{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"read_file","args":{"path":"b.go"}}}]},`+
			`"finishReason":"STOP"}]}}`,
	)
	if response.FinishReason != "tool_calls" {
		t.Fatalf("FinishReason = %q, want tool_calls", response.FinishReason)
	}
	calls := response.Message.GetToolCalls()
	if len(calls) != 2 {
		t.Fatalf("got %d tool calls, want 2", len(calls))
	}
	for i, wantPath := range []string{"a.go", "b.go"} {
		if calls[i].GetName() != "read_file" {
			t.Errorf("call %d name = %q, want read_file", i, calls[i].GetName())
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(calls[i].GetArguments()), &args); err != nil || args["path"] != wantPath {
			t.Errorf("call %d args = %q, want path=%s", i, calls[i].GetArguments(), wantPath)
		}
	}
}

func TestStreamFunctionCallArgumentsRespectsFactsAndRefusal(t *testing.T) {
	chatBody := map[string]any{
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}},
	}
	without := generateBody(chatBody, provider.Facts{}, true, false, provider.Schemas{})
	if without["toolConfig"] != nil {
		t.Fatalf("toolConfig = %v, want nil when StreamToolArgs is unknown", without["toolConfig"])
	}

	facts := provider.Facts{StreamToolArgs: provider.Yes}
	with := generateBody(chatBody, facts, true, false, provider.Schemas{})
	tc, _ := with["toolConfig"].(map[string]any)
	fcc, _ := tc["functionCallingConfig"].(map[string]any)
	if fcc["streamFunctionCallArguments"] != true {
		t.Fatalf("expected streamFunctionCallArguments=true, got %v", with["toolConfig"])
	}

	lessons := streamArgsRefusal(&provider.APIError{StatusCode: 400, Message: "Invalid value for streamFunctionCallArguments"}, with, facts)
	if len(lessons) != 1 || lessons[0].Field != fieldStreamToolArgs || lessons[0].Remedy != provider.RemedyDrop {
		t.Fatalf("streamArgsRefusal lessons = %+v, want drop %s", lessons, fieldStreamToolArgs)
	}
	facts.Refuse(lessons[0].Field, lessons[0].Remedy)
	retried := generateBody(chatBody, facts, true, false, provider.Schemas{})
	if retried["toolConfig"] != nil {
		t.Fatalf("expected toolConfig omitted after refusal, got %v", retried["toolConfig"])
	}
}
