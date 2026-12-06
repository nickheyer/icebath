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
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	chatcompletions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/chatcompletions/transport"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A kind that speaks Code Assist at the test's server
type assisted struct{ spec provider.Spec }

func (a assisted) Specs() []provider.Spec { return []provider.Spec{a.spec} }

// A client of the Gemini wire for a provider of the kind in a profile of its own, the provider's settings as given, its route at the kind's
// address with a token and a project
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
	// A known window and output, so nothing is asked of the network about the model
	if err := settings.Set(modelsconfig.Overrides, map[string]any{"assist": map[string]any{modelsconfig.EveryModel: map[string]any{
		modelsconfig.OverrideContext: 128000}}}); err != nil {
		t.Fatal(err)
	}
	wires := transport.New(settings)
	catalog := models.New(settings, &providers.Registry)
	r := &registrant{builder: chatcompletions.NewBuilder(&wires.Registry, settings, &providers.Registry, catalog), providers: &providers.Registry}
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
		t.Errorf("the turn said %q", got)
	}
	if len(sent) != 2 {
		t.Fatalf("%d requests went out", len(sent))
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
		t.Errorf("the first request was %v", first)
	}
	again, _ := second["request"].(map[string]any)
	if second["project"] != "proj-1" || second["model"] != "wire-model" || again["continuationToken"] != "tok-1" || second["continuationToken"] != nil {
		t.Errorf("the continuation was %v", second)
	}
	// A count goes to Code Assist's own method, the parts it reads under the model the kind sends
	tokens, err := made.(*client).Count(context.Background(), &provider.Request{Config: settings, Model: "asked-model",
		Messages: []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Hi"}}})
	if err != nil || tokens != 5 || len(counted) == 0 {
		t.Fatalf("the count gave %d, %v after %d counts", tokens, err, len(counted))
	}
	last, _ := counted[len(counted)-1]["request"].(map[string]any)
	if last["model"] != "models/wire-model" || last["contents"] == nil || last["project"] != nil || last["generationConfig"] != nil {
		t.Errorf("the count asked %v", counted[len(counted)-1])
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
		t.Errorf("the turn said %q", response.Message.GetText())
	}
	if proto != "HTTP/1.1" || alpn != "" {
		t.Errorf("the turn went over %s offering %q", proto, alpn)
	}
	if header.Get("Accept") != "" || header.Get("X-Goog-Api-Client") != "" || header.Get("User-Agent") != "antigravity/hub/2.37.0 (test)" ||
		header.Get("Authorization") != "Bearer token-1" || header.Get("Content-Type") != "application/json" {
		t.Errorf("the turn carried %v", header)
	}
}
