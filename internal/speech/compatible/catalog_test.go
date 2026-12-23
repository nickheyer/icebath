package compatible

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/speech"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// Settings the sample service reads in these tests.
const (
	sampleModel = "sample.model"
	sampleVoice = "sample.voice"
)

// sampled returns a job on a fresh profile that declares the sample service's model and voice settings.
func sampled(t *testing.T) *speech.Job {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "sample", Title: "Sample", About: "Sample speech service", Settings: []config.Setting{
		{Key: sampleModel, Title: "Model", About: "Model to use.", Default: "", Empty: true},
		{Key: sampleVoice, Title: "Voice", About: "Voice to use.", Default: "", Empty: true},
	}}})
	providers := provider.New(cfg)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	hk := hooks.New(cfg)
	tm := terminal.New(cfg, hk)
	sp := speech.New(cfg, packages.New(cfg), tm, &providers.Registry, &credentials.New().Registry, &transport.New(cfg).Registry,
		helpers, hk, &tools.New(cfg, nil).Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		cfg.Close()
	})
	return sp.Job(cfg)
}

// listed starts a service whose GET /models lists items, and whose other routes answer through rest when it is not nil.
func listed(t *testing.T, rest http.HandlerFunc, items ...map[string]any) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodGet && request.URL.Path == "/models" {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"data": items})
			return
		}
		if rest != nil {
			rest(w, request)
			return
		}
		http.NotFound(w, request)
	}))
	t.Cleanup(server.Close)
	return server
}

// ids returns the model IDs of rows.
func ids(rows []speech.Row) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.ID)
	}
	return out
}

// modelRefused is the error a service sends when it does not serve the model a request names.
func modelRefused() error {
	return &speech.APIError{Status: http.StatusNotFound, Body: map[string]any{"error": map[string]any{"message": "The model does not exist.",
		"param": "model"}}}
}

// A live voice session is offered only models with evidence that they hold one, while a person picking by hand also sees the models the
// service states nothing about, and a model an earlier session proved joins the offer.
func TestLiveVoiceIsOfferedOnlyModelsWithEvidence(t *testing.T) {
	job := sampled(t)
	server := listed(t, nil, map[string]any{"id": "model-a"},
		map[string]any{"id": "model-b", "input_modalities": []string{"audio", "text"}, "output_modalities": []string{"audio", "text"}},
		map[string]any{"id": "model-c", "input_modalities": []string{"text"}, "output_modalities": []string{"text"}})
	c := Catalog{Service: "sample", Base: server.URL, Key: "key-a"}
	ctx := context.Background()
	if rows, err := c.Offer(ctx, job, speech.KindLive); err != nil || !slices.Equal(ids(rows), []string{"model-b"}) {
		t.Fatalf("live offer = %v, %v; want only model-b", ids(rows), err)
	}
	if rows, err := c.Choices(ctx, job, speech.KindLive); err != nil || !slices.Equal(ids(rows), []string{"model-b", "model-a"}) {
		t.Fatalf("live choices = %v, %v; want model-b then model-a", ids(rows), err)
	}
	if rows, err := c.Offer(ctx, job, speech.KindTranscription); err != nil || !slices.Equal(ids(rows), []string{"model-a", "model-b"}) {
		t.Fatalf("transcription offer = %v, %v; want model-a then model-b", ids(rows), err)
	}
	c.Worked(job, speech.KindLive, "model-a")
	if rows, err := c.Offer(ctx, job, speech.KindLive); err != nil || !slices.Equal(ids(rows), []string{"model-a", "model-b"}) {
		t.Fatalf("live offer after a session = %v, %v; want model-a then model-b", ids(rows), err)
	}
}

// A call that keeps meeting refused models stops after its bound, and the next call goes on from the models no call refused.
func TestAttemptTriesABoundedNumberOfModels(t *testing.T) {
	job := sampled(t)
	var items []map[string]any
	for _, id := range []string{"model-a", "model-b", "model-c", "model-d", "model-e", "model-f", "model-g", "model-h", "model-i"} {
		items = append(items, map[string]any{"id": id})
	}
	server := listed(t, nil, items...)
	c := Catalog{Service: "sample", Base: server.URL, Key: "key-a"}
	ask := Ask{Setting: sampleModel, Kind: speech.KindTranscription, What: "transcription model", Most: 3}
	var tried []string
	refuse := func(model string) error {
		tried = append(tried, model)
		return modelRefused()
	}
	if _, err := c.Attempt(context.Background(), job, ask, refuse); err == nil {
		t.Fatal("an attempt that every model refused succeeded")
	}
	if !slices.Equal(tried, []string{"model-a", "model-b", "model-c"}) {
		t.Fatalf("first call tried %v; want the first three models", tried)
	}
	tried = nil
	ask.Most = 0
	if _, err := c.Attempt(context.Background(), job, ask, refuse); err == nil {
		t.Fatal("an attempt that every model refused succeeded")
	}
	if !slices.Equal(tried, []string{"model-d", "model-e", "model-f", "model-g", "model-h", "model-i"}) {
		t.Fatalf("second call tried %v; want the next %d models", tried, Tries)
	}
}

// A direct speech route names a model and voice the service accepted: a refused voice chosen automatically gives way to one the service
// lists, and a proven pair is not spoken again.
func TestVoicedProvesTheModelAndVoiceOnce(t *testing.T) {
	job := sampled(t)
	server := listed(t, nil, map[string]any{"id": "model-a"})
	c := Catalog{Service: "sample", Base: server.URL, Key: "key-a"}
	ctx := context.Background()
	var said []string
	pick := func(model string) (string, bool) {
		return c.Voice(ctx, job, sampleVoice, model), job.Text(sampleVoice, "") == ""
	}
	say := func(_ context.Context, model, voice, text string) error {
		said = append(said, model+"/"+voice)
		if voice != "voice-a" {
			return &speech.APIError{Status: http.StatusBadRequest, Body: map[string]any{"error": map[string]any{
				"message": "Unsupported voice.", "param": "voice", "supported_values": []any{"voice-a", "voice-b"}}}}
		}
		return nil
	}
	ask := Ask{Setting: sampleModel, Kind: speech.KindSpeech, What: "speech model"}
	model, voice, err := c.Voiced(ctx, job, ask, pick, say)
	if err != nil || model != "model-a" || voice != "voice-a" {
		t.Fatalf("Voiced = %q, %q, %v; want model-a with voice-a", model, voice, err)
	}
	if !slices.Equal(said, []string{"model-a/", "model-a/voice-a"}) {
		t.Fatalf("spoken %v; want the default voice refused, then voice-a", said)
	}
	if model, voice, err = c.Voiced(ctx, job, ask, pick, say); err != nil || model != "model-a" || voice != "voice-a" || len(said) != 2 {
		t.Fatalf("second Voiced = %q, %q, %v after %v; want the proven pair without speaking", model, voice, err, said)
	}
}

// A direct transcription route never names a configured model the service refuses: the model is proven with silence first, a refusal
// relays through the server, and a proven model is not probed again.
func TestHearingProvesAConfiguredModel(t *testing.T) {
	job := sampled(t)
	var mu sync.Mutex
	var probed []string
	server := listed(t, func(w http.ResponseWriter, request *http.Request) {
		model := request.FormValue("model")
		mu.Lock()
		probed = append(probed, model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if model != "model-a" {
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "The model does not exist.", "param": "model"}})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"text": ""})
	}, map[string]any{"id": "model-a"})
	c := Catalog{Service: "sample", Base: server.URL, Key: "key-a"}
	client := speech.OpenAI{Key: "key-a", BaseURL: server.URL, Timeout: 5 * time.Second}
	ask := Ask{Setting: sampleModel, Kind: speech.KindTranscription, What: "transcription model"}
	ctx := context.Background()
	if err := job.Config.Set(sampleModel, "model-z"); err != nil {
		t.Fatal(err)
	}
	if route := Hearing(ctx, job, c, client, ask); route.Direct || route.Reason == "" {
		t.Fatalf("a refused configured model routed %+v; want a relay with its reason", route)
	}
	if err := job.Config.Set(sampleModel, "model-a"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if route := Hearing(ctx, job, c, client, ask); !route.Direct || route.Model != "model-a" || route.Key != "key-a" {
			t.Fatalf("an accepted configured model routed %+v; want a direct route to model-a", route)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(probed, []string{"model-z", "model-a"}) {
		t.Fatalf("probed %v; want model-z, then model-a once", probed)
	}
}
