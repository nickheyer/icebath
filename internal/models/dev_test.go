package models

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// TestParseDevMatchesDev verifies that parseDev produces identical provider.Facts to Dev while tolerating polymorphic and unused fields.
func TestParseDevMatchesDev(t *testing.T) {
	rawFixture := map[string]any{
		"prov-one": map[string]any{
			"id":   "prov-one",
			"name": "Provider One",
			"env":  []any{"PROV_ONE_KEY"},
			"npm":  "@ai-sdk/openai",
			"api":  "https://example.invalid/v1",
			"doc":  "https://example.invalid/docs",
			"models": map[string]any{
				"rich-model": map[string]any{
					"id":                 "rich-model",
					"name":               "Rich Model",
					"canonical_model_id": "maker/rich-model",
					"type":               "chat",
					"description":        "long unused description text",
					"family":             "rich",
					"knowledge":          "2026-01",
					"last_updated":       "2026-02-01",
					"open_weights":       true,
					"attachment":         true,
					"tool_call":          true,
					"temperature":        false,
					"structured_output":  true,
					"reasoning":          true,
					"release_date":       "2026-01-15",
					"status":             "active",
					"limit":              map[string]any{"context": 200_000.0, "input": 150_000.0, "output": 32_000.0},
					"modalities":         map[string]any{"input": []any{"text", "audio"}, "output": []any{"text"}},
					"provider":           map[string]any{"npm": "@ai-sdk/anthropic"},
					"reasoning_options": []any{
						map[string]any{"type": "toggle"},
						map[string]any{"type": "effort", "values": []any{"low", "medium", "high"}, "default": "medium"},
						map[string]any{"type": "budget_tokens"},
					},
					"interleaved": map[string]any{"field": "reasoning_content"},
					"cost": map[string]any{
						"input":       0.0,
						"output":      12.5,
						"cache_read":  0.5,
						"cache_write": 1.25,
						"context_over_200k": map[string]any{
							"input":  6.0,
							"output": 24.0,
						},
						"tiers": []any{
							map[string]any{
								"tier":   map[string]any{"type": "context", "size": 128_000.0},
								"input":  4.0,
								"output": 18.0,
							},
						},
					},
					"experimental": map[string]any{
						"modes": map[string]any{
							"Priority": map[string]any{
								"cost": map[string]any{"input": 5.0, "output": 20.0},
								"provider": map[string]any{
									"body":    map[string]any{"service_tier": "priority"},
									"headers": map[string]any{"X-Tier": "fast"},
								},
							},
						},
					},
				},
				"bool-interleaved": map[string]any{
					"name":         "Bool Interleaved",
					"release_date": 1700000000.0,
					"status":       "deprecated",
					"interleaved":  true,
					"limit":        map[string]any{"context": 64_000.0},
					"cost":         map[string]any{"input": 1.0, "output": 2.0},
				},
			},
		},
		"prov-empty": map[string]any{
			"name": "Empty Provider",
		},
	}

	raw, err := json.Marshal(rawFixture)
	if err != nil {
		t.Fatal(err)
	}
	cat, err := parseDev(raw)
	if err != nil {
		t.Fatalf("parseDev failed: %v", err)
	}
	if !cat.has("prov-empty") {
		t.Fatal("empty provider block missing from parsed catalog")
	}
	prov := cat.provider("prov-one")
	if prov == nil {
		t.Fatal("prov-one missing from parsed catalog")
	}

	rawModels := rawFixture["prov-one"].(map[string]any)["models"].(map[string]any)
	for id, rawEntry := range rawModels {
		want := Dev(id, rawEntry.(map[string]any))
		got, ok := prov.lookup(id)
		if !ok {
			t.Fatalf("lookup(%q) returned false", id)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("model %q mismatch:\ngot:  %+v\nwant: %+v", id, got, want)
		}
	}
}

// TestSharedDevRegistryAcrossProfilesAndShed verifies one shared *devCatalog per DevURL across profiles, isolation for custom DevURL,
// Shed(false)/Shed(true) behavior, and non-mutating case-insensitive lookup.
func TestSharedDevRegistryAcrossProfilesAndShed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(kinds{})
	m := New(cfg, &p.Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "second"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	if err := cfg.Set(modelsconfig.DevEnabled, false); err != nil {
		t.Fatal(err)
	}
	secondCfg := cfg.In("second")
	if err := secondCfg.Set(modelsconfig.DevEnabled, false); err != nil {
		t.Fatal(err)
	}

	raw, err := json.Marshal(devFixture)
	if err != nil {
		t.Fatal(err)
	}
	sharedCache, _ := devCacheFiles(cfg, modelsconfig.DefaultDevURL)
	if err := os.MkdirAll(filepath.Dir(sharedCache), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sharedCache, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	catDefault := m.registry(cfg, false)
	catSecond := m.registry(secondCfg, false)
	if catDefault == nil || catSecond == nil {
		t.Fatal("expected loaded dev catalogs for both profiles")
	}
	if catDefault != catSecond {
		t.Fatalf("expected shared *devCatalog pointer across profiles, got %p vs %p", catDefault, catSecond)
	}

	// Case-insensitive lookup preserves queried ID and clones slices/maps.
	got, ok := m.devFacts(secondCfg, on("kind-unlisted", ""), "MODEL-A")
	if !ok || got.ID != "MODEL-A" || got.Window != 400_000 {
		t.Fatalf("case-insensitive lookup: ok=%v got=%+v", ok, got)
	}
	got.Inputs[0] = "mutated"
	got.Modes["extra"] = provider.Mode{}
	again, ok := m.devFacts(cfg, on("kind-unlisted", ""), "model-a")
	if !ok || slices.Contains(again.Inputs, "mutated") {
		t.Fatalf("cached Inputs mutated: %+v", again.Inputs)
	}
	if _, leaked := again.Modes["extra"]; leaked {
		t.Fatal("cached Modes mutated")
	}

	// Custom DevURL uses a separate registry entry.
	customURL := "https://custom-models.invalid/api.json"
	if err := secondCfg.Set(modelsconfig.DevURL, customURL); err != nil {
		t.Fatal(err)
	}
	customCache, _ := devCacheFiles(secondCfg, customURL)
	if err := os.WriteFile(customCache, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	catCustom := m.registry(secondCfg, false)
	if catCustom == nil || catCustom == catDefault {
		t.Fatalf("expected distinct *devCatalog for custom DevURL, got %p vs %p", catCustom, catDefault)
	}

	// Shed(false) drops folded index while keeping catalog data.
	m.Shed(false)
	prov := catDefault.provider("dev-test")
	prov.mu.Lock()
	foldedAfterSoft := prov.folded
	prov.mu.Unlock()
	if foldedAfterSoft != nil {
		t.Fatal("Shed(false) did not clear lazy folded index")
	}
	if r := m.devFor(modelsconfig.DefaultDevURL); r.data != catDefault {
		t.Fatal("Shed(false) dropped catalog data unexpectedly")
	}

	// Shed(true) drops catalog data and reloads cleanly from disk on next lookup.
	m.Shed(true)
	if r := m.devFor(modelsconfig.DefaultDevURL); r.data != nil {
		t.Fatal("Shed(true) did not clear catalog data")
	}
	reloaded, ok := m.devFacts(cfg, on("kind-unlisted", ""), "MODEL-A")
	if !ok || reloaded.Window != 400_000 {
		t.Fatalf("reload after Shed(true) failed: ok=%v got=%+v", ok, reloaded)
	}
}
