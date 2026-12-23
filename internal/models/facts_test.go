package models

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// kinds defines test provider specs: a listed kind, an unlisted kind sharing a models.dev entry, and a bare kind.
type kinds struct{}

func (kinds) Specs() []provider.Spec {
	return []provider.Spec{
		{Name: "kind-listed", BaseURL: "https://listed.invalid/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey,
			ModelsDevID: "dev-test", TierShares: map[string]string{"flex": "0.5"}},
		{Name: "kind-unlisted", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey, ModelsDevID: "dev-test"},
		{Name: "kind-bare", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey},
	}
}

// lister serves fixed listing rows for a single provider kind.
type lister struct {
	kind string
	rows []provider.Facts
}

func (l lister) Kinds() []string {
	return []string{l.kind}
}

func (l lister) List(_ context.Context, env *Env) ([]provider.Facts, bool) {
	if env.Route.Spec != l.kind {
		return nil, false
	}
	rows := make([]provider.Facts, len(l.rows))
	for i, row := range l.rows {
		rows[i] = row.Clone()
	}
	return rows, true
}

// devFixture provides synthetic models.dev entries for tests.
var devFixture = map[string]any{
	"dev-test": map[string]any{"models": map[string]any{
		"model-a": map[string]any{"name": "Model A", "type": "chat", "tool_call": true, "temperature": true, "release_date": "2026-01-02",
			"limit":             map[string]any{"context": 400_000.0, "output": 64_000.0},
			"modalities":        map[string]any{"input": []any{"text", "image"}, "output": []any{"text"}},
			"reasoning_options": []any{map[string]any{"type": "effort", "values": []any{"low", "high"}}},
			"interleaved":       map[string]any{"field": "reasoning_content"},
			"cost": map[string]any{"input": 3.0, "output": 15.0, "tiers": []any{map[string]any{
				"tier": map[string]any{"type": "context", "size": 200_000.0}, "input": 6.0, "output": 22.5}}},
			"experimental": map[string]any{"modes": map[string]any{"priority": map[string]any{
				"cost":     map[string]any{"input": 6.0, "output": 30.0},
				"provider": map[string]any{"body": map[string]any{"service_tier": "priority"}}}}}},
		"model-b": map[string]any{"name": "Model B", "tool_call": true, "release_date": "2026-03-04", "status": "deprecated",
			"limit": map[string]any{"context": 200_000.0}, "cost": map[string]any{"input": 1.0, "output": 2.0}},
		"vendor/model-e": map[string]any{"name": "Model E", "type": "embedding", "limit": map[string]any{"context": 8192.0}},
	}},
}

// listedRows defines fixed listing rows for kind-listed in test order.
var listedRows = []provider.Facts{
	{ID: "model-a", Window: 1_000_000},
	{ID: "model-c", Kind: "chat", Window: 128_000, Tools: provider.Yes, Price: &provider.Price{Input: "0.5", Output: "1"}},
	{ID: "model-free", Kind: "chat", Window: 32_000, Price: &provider.Price{Input: "0", Output: "0"}},
	{ID: "model-old", Kind: "chat", Window: 64_000, Deprecated: true},
	{ID: "model-hidden", Kind: "chat", Hidden: true},
	{ID: "vendor/model-embed", Kind: "embedding"},
}

// fixture creates a test Models host with test providers, lister, and cached models.dev data.
func fixture(t *testing.T) (*Models, *config.Config) {
	t.Helper()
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
	if err := os.MkdirAll(filepath.Join(cfg.ProfileDir("default"), "cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(modelsconfig.DevEnabled, false); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(devFixture)
	if err != nil {
		t.Fatal(err)
	}
	shared, _ := devCacheFiles(cfg, modelsconfig.DefaultDevURL)
	if err := os.MkdirAll(filepath.Dir(shared), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shared, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	m.Register(lister{kind: "kind-listed", rows: listedRows})
	return m, cfg
}

func on(kind, model string) provider.Route {
	return provider.Route{Provider: "own", Spec: kind, Model: model}
}

// TestListedFacts verifies parsing of model metadata from raw listing items.
func TestListedFacts(t *testing.T) {
	item := map[string]any{"id": "vendor/model-a", "name": "Model A", "context_length": 131_072.0,
		"top_provider":         map[string]any{"max_completion_tokens": 8192.0},
		"pricing":              map[string]any{"prompt": "0.000001", "completion": "0.000002"},
		"supported_parameters": []any{"tools", "temperature", "reasoning"},
		"architecture":         map[string]any{"input_modalities": []any{"text", "image"}, "output_modalities": []any{"text"}},
		"reasoning":            map[string]any{"supported_efforts": []any{"low", "high"}, "mandatory": true}}
	facts, ok := Listed(item)
	switch {
	case !ok || facts.ID != "vendor/model-a" || facts.Title != "Model A":
		t.Fatalf("unexpected id/title: %+v", facts)
	case facts.Window != 131_072 || facts.MaxOutput != 8192:
		t.Fatalf("unexpected window/output: %d %d", facts.Window, facts.MaxOutput)
	case facts.Price == nil || facts.Price.Input != "1" || facts.Price.Output != "2":
		t.Fatalf("unexpected price: %+v", facts.Price)
	case facts.Tools != provider.Yes || facts.Temperature != provider.Yes || !facts.Takes("image") || !facts.Chat():
		t.Fatalf("unexpected capabilities: %+v", facts)
	case !facts.Reasoning.Takes || !facts.Reasoning.Mandatory || !slices.Equal(facts.Reasoning.Efforts, []string{"low", "high"}):
		t.Fatalf("unexpected reasoning: %+v", facts.Reasoning)
	}
	if _, ok := Listed(map[string]any{"name": ""}); ok {
		t.Fatal("expected item without id to be skipped")
	}
	if facts, _ := Listed(map[string]any{"key": "vendor/model-v", "type": "vlm"}); !facts.Chat() || !facts.Takes("image") {
		t.Fatalf("expected vision type to support images: %+v", facts)
	}
	if facts, _ := Listed(map[string]any{"id": "vendor/model-s", "type": "tts"}); facts.Chat() || facts.Kind != "speech" {
		t.Fatalf("expected speech type: %+v", facts)
	}
}

// TestShownFacts verifies Ollama show response parsing for local and remote servers.
func TestShownFacts(t *testing.T) {
	data := map[string]any{"parameters": "num_ctx                        32768",
		"model_info":   map[string]any{"arch.context_length": 131_072.0, "arch.vision.block_count": 24.0},
		"capabilities": []any{"completion", "tools", "thinking"}}
	facts, ok := shownFacts("model-a", data, true)
	if !ok || facts.Window != 32_768 || facts.Largest != 131_072 || !facts.Takes("image") || facts.Tools != provider.Yes ||
		!facts.Reasoning.Takes || !facts.Chat() {
		t.Fatalf("local server mismatch: %+v", facts)
	}
	if facts, _ := shownFacts("model-a", data, false); facts.Window != 131_072 || facts.Largest != 0 {
		t.Fatalf("remote server mismatch: %+v", facts)
	}
	if _, ok := shownFacts("model-a", nil, true); ok {
		t.Fatal("expected empty reply to return false")
	}
}

// TestDevFacts verifies models.dev limit, reasoning option, tier, and mode parsing.
func TestDevFacts(t *testing.T) {
	entry := devFixture["dev-test"].(map[string]any)["models"].(map[string]any)["model-a"].(map[string]any)
	facts := Dev("model-a", entry)
	switch {
	case facts.Window != 400_000 || facts.MaxOutput != 64_000 || facts.Kind != "chat" || !facts.Takes("image"):
		t.Fatalf("limits mismatch: %+v", facts)
	case !facts.Reasoning.Takes || !facts.Reasoning.Mandatory || facts.Reasoning.Carrier != "reasoning_content":
		t.Fatalf("reasoning mismatch: %+v", facts.Reasoning)
	case facts.Price == nil || facts.Price.Threshold != 200_000 || facts.Price.Above == nil || facts.Price.Above.Output != "22.5":
		t.Fatalf("context tier mismatch: %+v", facts.Price)
	case facts.Modes["priority"].Price == nil || facts.Modes["priority"].Body["service_tier"] != "priority":
		t.Fatalf("modes mismatch: %+v", facts.Modes)
	case facts.Released.IsZero():
		t.Fatal("expected release date to be set")
	}
}

// TestContextLengthOrder verifies context window precedence across overrides, listings, refusals, models.dev, and defaults.
func TestContextLengthOrder(t *testing.T) {
	m, cfg := fixture(t)
	ctx := context.Background()
	length := func(kind, model string) int { return m.ContextLength(ctx, cfg, on(kind, model)) }
	if n := length("kind-listed", "model-a"); n != 1_000_000 {
		t.Fatalf("listing window = %d, want 1000000", n)
	}
	if n := length("kind-unlisted", "model-a"); n != 400_000 {
		t.Fatalf("models.dev window = %d, want 400000", n)
	}
	if n := length("kind-listed", "model-unknown"); n != DefaultContext {
		t.Fatalf("unknown model window = %d, want %d", n, DefaultContext)
	}
	m.LearnWindow(cfg, on("kind-listed", "model-a"), 500_000)
	if n := length("kind-listed", "model-a"); n != 500_000 {
		t.Fatalf("refusal-capped window = %d, want 500000", n)
	}
	m.LearnWindow(cfg, on("kind-listed", "model-unknown"), 90_000)
	if n := length("kind-listed", "model-unknown"); n != 90_000 {
		t.Fatalf("learned window = %d, want 90000", n)
	}
	m.ForgetWindow(cfg, on("kind-listed", "model-unknown"))
	if n := length("kind-listed", "model-unknown"); n != DefaultContext {
		t.Fatalf("forgotten window = %d, want %d", n, DefaultContext)
	}
	if err := cfg.Set(modelsconfig.Overrides, map[string]any{"own": map[string]any{"model-a": map[string]any{
		modelsconfig.OverrideContext: 300_000, modelsconfig.OverrideVision: false}}}); err != nil {
		t.Fatal(err)
	}
	m.of(cfg).forgetWindows()
	if n := length("kind-listed", "model-a"); n != 300_000 {
		t.Fatalf("override window = %d, want 300000", n)
	}
	if m.Facts(ctx, cfg, on("kind-listed", "model-a")).Takes("image") {
		t.Fatal("expected override to disable vision")
	}
}

// TestCatalog verifies catalog ordering, notes, models.dev enrichment, stand-ins, and kind filtering.
func TestCatalog(t *testing.T) {
	m, cfg := fixture(t)
	ctx := context.Background()
	catalog := m.Catalog(ctx, cfg, on("kind-listed", ""), false)
	if want := []string{"model-a", "model-c", "model-free", "model-old"}; !slices.Equal(catalog.IDs, want) || catalog.StandIn {
		t.Fatalf("listed catalog = %v (standIn=%v), want %v", catalog.IDs, catalog.StandIn, want)
	}
	notes := map[string]string{}
	for _, row := range catalog.Rows {
		notes[row.Facts.ID] = row.Note
	}
	if notes["model-free"] != "free" || notes["model-old"] != "deprecated" || notes["model-a"] != "" {
		t.Fatalf("unexpected notes: %v", notes)
	}
	if row, ok := catalog.Row("model-a"); !ok || row.Facts.MaxOutput != 64_000 || row.Facts.Window != 1_000_000 {
		t.Fatalf("models.dev enrichment mismatch: %+v", row)
	}
	stand := m.Catalog(ctx, cfg, on("kind-unlisted", ""), false)
	if want := []string{"model-b", "model-a"}; !slices.Equal(stand.IDs, want) || !stand.StandIn || stand.Unlisted == nil || !stand.Unlisted.None {
		t.Fatalf("stand-in catalog = %v (standIn=%v, unlisted=%+v)", stand.IDs, stand.StandIn, stand.Unlisted)
	}
	bare := m.Catalog(ctx, cfg, on("kind-bare", ""), false)
	if len(bare.IDs) != 0 || bare.StandIn || bare.Unlisted == nil || bare.Unlisted.Reason("Bare") == "" {
		t.Fatalf("bare catalog mismatch: %+v", bare)
	}
	if rows := m.OfKind(ctx, cfg, on("kind-listed", ""), "embedding"); len(rows) != 1 || rows[0].ID != "vendor/model-embed" {
		t.Fatalf("embedding rows mismatch: %+v", rows)
	}
}

// TestSelection verifies default model, helper model, and vision model selection rules.
func TestSelection(t *testing.T) {
	day := func(n int) time.Time { return time.Date(2026, 1, n, 0, 0, 0, 0, time.UTC) }
	rows := []provider.Facts{{ID: "model-a", Kind: "chat", Tools: provider.Yes, Released: day(1)},
		{ID: "model-b", Kind: "chat", Tools: provider.Yes, Released: day(9)}, {ID: "model-c", Kind: "chat", Rank: 2},
		{ID: "model-d", Kind: "chat", Rank: 1, Deprecated: true}, {ID: "vendor/model-e", Kind: "embedding", Default: true}}
	if got := pickDefault(rows, nil, nil); got != "model-c" {
		t.Fatalf("best ranked = %s, want model-c", got)
	}
	rows[2].Rank = 0
	if got := pickDefault(rows, nil, nil); got != "model-b" {
		t.Fatalf("newest tool model = %s, want model-b", got)
	}
	rows[0].Default = true
	if got := pickDefault(rows, nil, nil); got != "model-a" {
		t.Fatalf("explicit default = %s, want model-a", got)
	}
	if got := pickDefault(rows, []string{"model-c"}, nil); got != "model-c" {
		t.Fatalf("picked model = %s, want model-c", got)
	}
	if got := pickDefault(rows, []string{"model-z"}, nil); got != "model-z" {
		t.Fatalf("unlisted picked model = %s, want model-z", got)
	}
	if got := pickDefault([]provider.Facts{{ID: "model-x", Kind: "chat"}, {ID: "model-y", Kind: "chat"}}, nil, nil); got != "model-x" {
		t.Fatalf("first row = %s, want model-x", got)
	}
	if got := pickDefault(nil, nil, nil); got != "" {
		t.Fatalf("empty rows = %s, want empty", got)
	}

	m, cfg := fixture(t)
	ctx := context.Background()
	if got := m.HelperModel(ctx, cfg, on("kind-listed", "model-a"), ""); got != "model-c" {
		t.Fatalf("helper model = %s, want model-c", got)
	}
	if got := m.HelperModel(ctx, cfg, on("kind-listed", "model-a"), "model-set"); got != "model-set" {
		t.Fatalf("configured helper model = %s, want model-set", got)
	}
	if got, ok := m.VisionModel(ctx, cfg, on("kind-listed", "model-c")); !ok || got != "model-a" {
		t.Fatalf("vision model = %s (%v), want model-a", got, ok)
	}
	if got, ok := m.VisionModel(ctx, cfg, on("kind-listed", "model-a")); !ok || got != "model-a" {
		t.Fatalf("primary vision model = %s (%v), want model-a", got, ok)
	}
	if got := m.RouteDefault(ctx, cfg, on("kind-listed", "")); got != "model-a" {
		t.Fatalf("route default = %s, want model-a", got)
	}
}

// TestCost verifies cost calculation across listings, models.dev tiers and modes, and kind tier shares.
func TestCost(t *testing.T) {
	m, cfg := fixture(t)
	ctx := context.Background()
	tenth := provider.Usage{Input: 100_000, Output: 100_000}
	at := func(tier string, usage provider.Usage) provider.Usage {
		usage.Tier = tier
		return usage
	}
	for _, c := range []struct {
		name, kind, model string
		usage             provider.Usage
		want              string
	}{
		{"listing price", "kind-listed", "model-c", tenth, "0.1500"},
		{"models.dev price", "kind-listed", "model-a", tenth, "1.8000"},
		{"explicit default tier", "kind-listed", "model-a", at("default", tenth), "1.8000"},
		{"context tier", "kind-listed", "model-a", provider.Usage{Input: 300_000}, "1.8000"},
		{"mode price", "kind-listed", "model-a", at("priority", tenth), "3.6000"},
		{"kind tier share", "kind-listed", "model-a", at("flex", tenth), "0.9000"},
		{"models.dev price without listing", "kind-unlisted", "model-b", tenth, "0.3000"},
	} {
		got := m.Cost(ctx, cfg, on(c.kind, c.model), c.usage)
		if got.USD == nil || got.USD.FloatString(4) != c.want {
			t.Errorf("%s: %v (%s, %v), want %s", c.name, got.USD, got.Status, got.Notes, c.want)
		}
	}
	if got := m.Cost(ctx, cfg, on("kind-listed", "model-a"), at("ultra", tenth)); got.Status != "unknown" || len(got.Notes) != 1 ||
		got.Notes[0] != "ultra tier pricing is not published for this model" {
		t.Errorf("unknown tier cost = %+v", got)
	}
	if got := m.Cost(ctx, cfg, on("kind-listed", "model-unknown"), tenth); got.Status != "unknown" || len(got.Notes) != 1 ||
		got.Notes[0] != unpublished {
		t.Errorf("unpriced model cost = %+v", got)
	}
	if price, ok := m.TierPrice(cfg, on("kind-listed", "model-a"), "flex"); !ok || price.Input != "1.5" || price.Output != "7.5" {
		t.Errorf("flex TierPrice = %+v (%v)", price, ok)
	}
	if price, ok := m.ShownPrice(cfg, on("kind-listed", "model-c")); !ok || price.Input != "0.5" {
		t.Errorf("listing ShownPrice = %+v (%v)", price, ok)
	}
}

// TestLearned verifies timeout floor calculation and learned refusal persistence.
func TestLearned(t *testing.T) {
	m, cfg := fixture(t)
	route := on("kind-listed", "model-c")
	if floor := m.TimeoutFloor(cfg, route); floor != (Floor{}) {
		t.Fatalf("expected empty floor before observations, got %+v", floor)
	}
	m.Observe(cfg, route, 2*time.Second, 5*time.Second)
	m.Observe(cfg, route, 3*time.Second, time.Second)
	if floor := m.TimeoutFloor(cfg, route); floor.FirstEvent != 6*time.Second || floor.Silence != 10*time.Second {
		t.Fatalf("unexpected floor: %+v", floor)
	}
	for range pacesKept {
		m.Observe(cfg, route, time.Second, time.Second)
	}
	if floor := m.TimeoutFloor(cfg, route); floor.FirstEvent != 2*time.Second || floor.Silence != 2*time.Second {
		t.Fatalf("unexpected floor after eviction: %+v", floor)
	}
	m.LearnRefusal(cfg, route, "temperature", "omit")
	if got := m.Refusals(cfg, route)["temperature"]; got != "omit" {
		t.Fatalf("unexpected refusals: %v", m.Refusals(cfg, route))
	}
	if got := m.Facts(context.Background(), cfg, route).Refused["temperature"]; got != "omit" {
		t.Fatalf("unexpected refusal in facts: %q", got)
	}
	if other := m.Refusals(cfg, on("kind-listed", "model-a")); len(other) != 0 {
		t.Fatalf("refusal leaked to another model: %v", other)
	}
}
