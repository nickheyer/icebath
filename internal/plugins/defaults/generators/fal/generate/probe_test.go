package generate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	falconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/generators/fal/config"
)

// probeConfig creates a temporary profile configured with FAL image and video settings.
func probeConfig(t *testing.T) *config.Config {
	t.Helper()
	t.Setenv("FAL_KEY", "")
	t.Setenv("FAL_KEY_ID", "")
	t.Setenv("FAL_KEY_SECRET", "")
	t.Setenv("FAL_VIDEO_MODEL", "")
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{
		{Key: generationconfig.ImageKey, Title: "Images"},
		{Key: generationconfig.VideoKey, Title: "Videos"},
	})
	falconfig.Register(cfg, func(*config.Config, string) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// TestCheckKeyUsesFirstListedModelWhenUnconfigured verifies that key verification resolves the first listed text-to-image model when no model is configured.
func TestCheckKeyUsesFirstListedModelWhenUnconfigured(t *testing.T) {
	var mu sync.Mutex
	var pricedIDs []string
	var pricedAuth []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/models":
			if r.URL.Query().Get("category") == textToImage {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"models": []map[string]any{
						{"endpoint_id": "vendor/model-a", "metadata": map[string]any{"category": textToImage, "display_name": "Model A"}},
						{"endpoint_id": "vendor/model-b", "metadata": map[string]any{"category": textToImage, "display_name": "Model B"}},
					},
					"has_more": false,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"models": []any{}, "has_more": false})
		case "/models/pricing":
			mu.Lock()
			pricedIDs = append(pricedIDs, r.URL.Query().Get("endpoint_id"))
			pricedAuth = append(pricedAuth, r.Header.Get("Authorization"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"prices": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	cfg := probeConfig(t)
	if err := cfg.Set(falconfig.APIKey, falKey); err != nil {
		t.Fatal(err)
	}

	status, configured, err := checkKey(context.Background(), cfg, srv.URL)
	if err != nil || !configured || status != http.StatusOK {
		t.Fatalf("checkKey = (status=%d, configured=%v, err=%v), want (200, true, nil)", status, configured, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pricedIDs) == 0 {
		t.Fatal("expected pricing request to be sent")
	}
	last := len(pricedIDs) - 1
	if pricedIDs[last] != "vendor/model-a" {
		t.Fatalf("pricing endpoint_id = %q, want %q", pricedIDs[last], "vendor/model-a")
	}
	if pricedAuth[last] != "Key "+falKey {
		t.Fatalf("pricing Authorization = %q, want %q", pricedAuth[last], "Key "+falKey)
	}
}

// TestCheckKeyErrorsWhenListingUnavailable verifies that checkKey reports an error when no model is configured and the listing cannot be read.
func TestCheckKeyErrorsWhenListingUnavailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	cfg := probeConfig(t)
	if err := cfg.Set(falconfig.APIKey, falKey); err != nil {
		t.Fatal(err)
	}
	_, configured, err := checkKey(context.Background(), cfg, srv.URL)
	if !configured || err == nil {
		t.Fatalf("checkKey = (configured=%v, err=%v), want (true, non-nil error)", configured, err)
	}
}
