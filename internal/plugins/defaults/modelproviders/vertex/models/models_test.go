package models

import (
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

func TestRow(t *testing.T) {
	served, ok := Row(map[string]any{"name": "publishers/vendor-a/models/model-a", "versionId": "001", "launchStage": "GA",
		"openSourceCategory": "PROPRIETARY", "supportedActions": map[string]any{"openGenerationAiStudio": map[string]any{}}})
	if !ok || served.ID != "vendor-a/model-a" || served.Vendor != "vendor-a" || served.Canonical != "model-a" || served.Hidden || served.Deprecated {
		t.Fatalf("model-a facts are wrong: %+v", served)
	}
	if !slices.Equal(served.APIs, []provider.APIMode{provider.ModeChatCompletions}) || served.Extra[ExtraVersion] != "001" {
		t.Fatalf("model-a API or version is wrong: %+v", served)
	}
	messages, ok := Row(map[string]any{"name": "publishers/anthropic/models/model-b", "versionId": "20990101"})
	if !ok || messages.ID != "model-b@20990101" || messages.Canonical != "model-b" ||
		!slices.Equal(messages.APIs, []provider.APIMode{provider.ModeAnthropicMessages}) {
		t.Fatalf("model-b facts are wrong: %+v", messages)
	}
	deployed, ok := Row(map[string]any{"name": "publishers/vendor-c/models/model-c", "launchStage": "DEPRECATED",
		"supportedActions": map[string]any{"deploy": map[string]any{}}})
	if !ok || !deployed.Hidden || !deployed.Deprecated {
		t.Fatalf("model-c facts are wrong: %+v", deployed)
	}
	if _, ok := Row(map[string]any{"name": "models/model-d"}); ok {
		t.Fatal("expected Row to reject invalid resource name")
	}
}

func TestTarget(t *testing.T) {
	origin, project, ok := target("https://region-a-aiplatform.googleapis.com/v1beta1/projects/project-a/locations/region-a/endpoints/openapi")
	if !ok || origin != "https://region-a-aiplatform.googleapis.com" || project != "project-a" {
		t.Fatalf("target returned (%q, %q, %v)", origin, project, ok)
	}
	if _, _, ok := target("https://aiplatform.googleapis.com"); ok {
		t.Fatal("expected target to reject URL without project")
	}
}
