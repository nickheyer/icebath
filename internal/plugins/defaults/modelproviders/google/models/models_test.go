package models

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/models"
	googleconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/google/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

func decoded(t *testing.T, raw string) any {
	t.Helper()
	var data any
	if err := json.Unmarshal([]byte(raw), &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestPageReadsNativeListing(t *testing.T) {
	rows, next, ok := Page(decoded(t, `{"models": [
		{"name": "models/model-a", "baseModelId": "model-base", "version": "001", "displayName": "Model A", "inputTokenLimit": 1048576,
		 "outputTokenLimit": 65536, "supportedGenerationMethods": ["generateContent", "countTokens", "createCachedContent"],
		 "temperature": 1, "maxTemperature": 2, "topP": 0.95, "topK": 64, "thinking": true},
		{"name": "models/model-b", "supportedGenerationMethods": ["embedContent"]},
		{"name": "models/model-c", "supportedGenerationMethods": ["bidiGenerateContent"]},
		{"displayName": "no name"}
	], "nextPageToken": "page-2"}`))
	if !ok || next != "page-2" || len(rows) != 3 {
		t.Fatalf("Page = %d rows, next %q, ok %v", len(rows), next, ok)
	}
	a := rows[0]
	if a.ID != "model-a" || a.Title != "Model A" || a.Canonical != "model-base" || a.Window != 1048576 || a.MaxInput != 1048576 ||
		a.MaxOutput != 65536 || a.Kind != "chat" || a.Caching != provider.Yes || a.Temperature != provider.Yes {
		t.Fatalf("model-a = %+v", a)
	}
	if !a.Reasoning.Known || !a.Reasoning.Takes {
		t.Fatalf("model-a reasoning = %+v", a.Reasoning)
	}
	if a.Extra[ExtraMaxTemperature] != 2.0 || a.Extra[ExtraTopK] != 64.0 || a.Extra[ExtraVersion] != "001" {
		t.Fatalf("model-a extra = %v", a.Extra)
	}
	if b := rows[1]; b.Kind != "embedding" || b.Caching != provider.No || b.Hidden {
		t.Fatalf("model-b = %+v", b)
	}
	if c := rows[2]; !c.Hidden || c.Kind != "" {
		t.Fatalf("model-c = %+v", c)
	}
}

func TestPageShapes(t *testing.T) {
	if _, next, ok := Page(decoded(t, `{"models": [{"name": "models/model-a"}]}`)); !ok || next != "" {
		t.Fatalf("last page: next %q, ok %v", next, ok)
	}
	rows, next, ok := Page(decoded(t, `{"data": [{"id": "model-d", "object": "model"}]}`))
	if !ok || next != "" || len(rows) != 1 || rows[0].ID != "model-d" {
		t.Fatalf("data reply = %+v, %q, %v", rows, next, ok)
	}
	if rows, _, ok := Page(decoded(t, `{"error": {"code": 403}}`)); ok || rows != nil {
		t.Fatalf("error reply = %+v, %v", rows, ok)
	}
}

const assistListing = `{"models":{
	"model-a-high":{"displayName":"Model A (High)","model":"MODEL_A_HIGH","maxTokens":1048576,"maxOutputTokens":65536,
		"supportsImages":true,"supportsThinking":true,"quotaInfo":{"remainingFraction":0.6,"resetTime":"2026-12-06T00:00:00Z"}},
	"model-a-xhigh":{"displayName":"Model A (XHigh)","model":"MODEL_A_XHIGH","maxTokens":1048576,"maxOutputTokens":65536,
		"supportsImages":true,"supportsThinking":true,"quotaInfo":{"remainingFraction":0.4,"resetTime":"2026-12-07T00:00:00Z"}},
	"model-b":{"displayName":"Model B","model":"MODEL_B","maxTokens":1048576,"maxOutputTokens":65536,"supportsThinking":true},
	"model-c":{"displayName":"Model C","maxTokens":200000,"maxOutputTokens":64000,"supportsThinking":true,"modelProvider":"MODEL_PROVIDER_MAKER"},
	"model-internal":{"displayName":"Internal","maxTokens":1,"maxOutputTokens":1,"isInternal":true},
	"model-d":{"displayName":"Model D","maxTokens":65536,"maxOutputTokens":32768,"outputModalities":["TEXT","IMAGE"]}},
	"groupedModels":{"model-a":{"supportedThinkingLevels":[{"thinkingSuffix":"xhigh"},{"thinkingSuffix":"high"},{"thinkingSuffix":"low"}]}},
	"agentModelSorts":[{"groups":[{"modelIds":["model-c","model-a-xhigh"]}]}]}`

func kind(name string) (provider.Spec, bool) {
	if name == "maker" {
		return provider.Spec{Name: name, Mode: provider.ModeAnthropicMessages}, true
	}
	return provider.Spec{}, false
}

func TestTheListingGroupsVariantsUnderOneModel(t *testing.T) {
	var payload map[string]any
	if err := json.Unmarshal([]byte(assistListing), &payload); err != nil {
		t.Fatal(err)
	}
	rows := Catalog(payload, kind)
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	want := []string{"model-c", "model-a", "model-b", "model-d"}
	if !slices.Equal(ids, want) {
		t.Fatalf("got models %v, want %v", ids, want)
	}
	grouped := rows[1]
	if grouped.Title != "Model A" || grouped.Reasoning.Default != "high" || len(grouped.Reasoning.Efforts) != 2 ||
		grouped.Reasoning.Efforts[0] != "high" || grouped.Window != 1048576 || grouped.Rank != 2 || grouped.Default {
		t.Errorf("unexpected grouped model: %+v", grouped)
	}
	if got := Variant(grouped, "model-a", "xhigh"); got != "model-a-xhigh" {
		t.Errorf("Variant(xhigh) = %s, want model-a-xhigh", got)
	}
	if got := Variant(grouped, "model-a", "minimal"); got != "model-a-high" {
		t.Errorf("Variant(minimal) = %s, want model-a-high", got)
	}
	if got := Enum(grouped, "model-a-xhigh"); got != "MODEL_A_XHIGH" {
		t.Errorf("Enum = %q, want MODEL_A_XHIGH", got)
	}
	left, resets, ok := Remaining(grouped)
	if !ok || left != 0.4 || !resets.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Remaining = (%v, %v, %v)", left, resets, ok)
	}
	if signed := rows[0]; !signed.Default || signed.Vendor != "maker" || !signed.Reasoning.Budget {
		t.Errorf("unexpected signed vendor model: %+v", signed)
	}
	if plain := rows[2]; Variant(plain, "model-b", "high") != "model-b" || len(plain.Reasoning.Efforts) != 4 || plain.Vendor != "" {
		t.Errorf("unexpected ungrouped model: %+v", plain)
	}
	if image := rows[3]; image.Kind != "image" {
		t.Errorf("unexpected image model: %+v", image)
	}
}

func TestUnauthenticatedAssistRouteListsNothing(t *testing.T) {
	rows, ok := lister{}.List(context.Background(), &models.Env{
		Route: provider.Route{Spec: googleconfig.Name, Auth: provider.AuthOAuth},
	})
	if ok || len(rows) != 0 {
		t.Fatalf("expected empty list when unauthenticated, got %+v", rows)
	}
}

func TestVertexRow(t *testing.T) {
	served, ok := VertexRow(map[string]any{"name": "publishers/vendor-a/models/model-a", "versionId": "001", "launchStage": "GA",
		"openSourceCategory": "PROPRIETARY", "supportedActions": map[string]any{"openGenerationAiStudio": map[string]any{}}})
	if !ok || served.ID != "vendor-a/model-a" || served.Vendor != "vendor-a" || served.Canonical != "model-a" || served.Hidden || served.Deprecated {
		t.Fatalf("model-a facts are wrong: %+v", served)
	}
	if !slices.Equal(served.APIs, []provider.APIMode{provider.ModeChatCompletions}) || served.Extra[ExtraVertexVersion] != "001" {
		t.Fatalf("model-a API or version is wrong: %+v", served)
	}
	messages, ok := VertexRow(map[string]any{"name": "publishers/anthropic/models/model-b", "versionId": "20990101"})
	if !ok || messages.ID != "model-b@20990101" || messages.Canonical != "model-b" ||
		!slices.Equal(messages.APIs, []provider.APIMode{provider.ModeAnthropicMessages}) {
		t.Fatalf("model-b facts are wrong: %+v", messages)
	}
	deployed, ok := VertexRow(map[string]any{"name": "publishers/vendor-c/models/model-c", "launchStage": "DEPRECATED",
		"supportedActions": map[string]any{"deploy": map[string]any{}}})
	if !ok || !deployed.Hidden || !deployed.Deprecated {
		t.Fatalf("model-c facts are wrong: %+v", deployed)
	}
	if _, ok := VertexRow(map[string]any{"name": "models/model-d"}); ok {
		t.Fatal("expected VertexRow to reject invalid resource name")
	}
}

func TestVertexTarget(t *testing.T) {
	origin, project, ok := vertexTarget("https://region-a-aiplatform.googleapis.com/v1beta1/projects/project-a/locations/region-a/endpoints/openapi")
	if !ok || origin != "https://region-a-aiplatform.googleapis.com" || project != "project-a" {
		t.Fatalf("vertexTarget returned (%q, %q, %v)", origin, project, ok)
	}
	if _, _, ok := vertexTarget("https://aiplatform.googleapis.com"); ok {
		t.Fatal("expected vertexTarget to reject URL without project")
	}
}
