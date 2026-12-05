package models

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	azurefoundryprovider "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/azurefoundry/provider"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

func item(t *testing.T, raw string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAProjectDeploymentStatesItsModelAndAbilities(t *testing.T) {
	facts, ok := ProjectDeployment(item(t, `{"type": "ModelDeployment", "name": "deployment-a", "modelName": "model-a",
		"modelVersion": "2026-04-16", "modelPublisher": "Vendor A", "capabilities": {"chat_completion": "true", "responses": "true",
		"maxContextToken": "200000", "maxOutputToken": 32000, "embeddings": "false", "unknown_flag": "true"},
		"sku": {"name": "GlobalStandard", "capacity": 10, "family": "", "size": "", "tier": ""}}`))
	if !ok {
		t.Fatal("a deployment with a name was not read")
	}
	if facts.ID != "deployment-a" || facts.Canonical != "model-a" || facts.Vendor != "Vendor A" {
		t.Errorf("the deployment reads as %q of %q by %q", facts.ID, facts.Canonical, facts.Vendor)
	}
	if facts.Kind != "chat" || !slices.Equal(facts.APIs, []provider.APIMode{provider.ModeChatCompletions, provider.ModeCodexResponses}) {
		t.Errorf("the deployment's kind and APIs are %q %v", facts.Kind, facts.APIs)
	}
	if facts.Window != 200000 || facts.MaxOutput != 32000 {
		t.Errorf("the deployment's sizes are %d and %d", facts.Window, facts.MaxOutput)
	}
	if facts.Extra[azurefoundryprovider.SKUKey] != "GlobalStandard" || facts.Extra[azurefoundryprovider.VersionKey] != "2026-04-16" {
		t.Errorf("the deployment's extra facts are %v", facts.Extra)
	}
	if _, ok := ProjectDeployment(item(t, `{"type": "ModelDeployment", "modelName": "model-a"}`)); ok {
		t.Error("a deployment without a name was read")
	}
	odd, ok := ProjectDeployment(item(t, `{"name": "deployment-c", "capabilities": ["chat"]}`))
	if !ok || odd.Kind != "" || len(odd.APIs) != 0 {
		t.Errorf("unknown capabilities gave facts: %+v", odd)
	}
}

func TestAnOpenAIDeploymentStatesItsModelAndStatus(t *testing.T) {
	facts, ok := OpenAIDeployment(item(t, `{"object": "deployment", "id": "deployment-b", "model": "vendor/model-b", "status": "failed",
		"created_at": 1700000000, "scale_settings": {"scale_type": "standard"}}`))
	if !ok || facts.ID != "deployment-b" || facts.Canonical != "vendor/model-b" || !facts.Hidden {
		t.Fatalf("the deployment reads as %+v, %v", facts, ok)
	}
	if facts.Extra[deployedKey] != time.Unix(1700000000, 0).UTC().Format(time.RFC3339) {
		t.Errorf("the deployment was made at %v", facts.Extra[deployedKey])
	}
	ready, _ := OpenAIDeployment(item(t, `{"id": "deployment-a", "model": "model-a", "status": "succeeded"}`))
	if ready.Hidden {
		t.Error("a deployment that succeeded is hidden")
	}
}

func TestABaseModelStatesItsKindAndDeprecation(t *testing.T) {
	now := time.Unix(1800000000, 0)
	old, ok := BaseModel(item(t, `{"id": "model-a", "created_at": 1600000000, "lifecycle_status": "generally-available",
		"capabilities": {"chat_completion": true, "completion": false, "embeddings": false, "fine_tune": false, "inference": true},
		"deprecation": {"inference": 1700000000}}`), now)
	if !ok || old.Kind != "chat" || !old.Deprecated || !slices.Equal(old.APIs, []provider.APIMode{provider.ModeChatCompletions}) {
		t.Errorf("a model past its inference end reads as %+v", old)
	}
	if !old.Released.Equal(time.Unix(1600000000, 0)) {
		t.Errorf("the model was released %v", old.Released)
	}
	current, _ := BaseModel(item(t, `{"id": "vendor/model-b", "capabilities": {"embeddings": true}, "deprecation": {"inference": 1900000000}}`), now)
	if current.Kind != "embedding" || current.Deprecated {
		t.Errorf("a model before its inference end reads as %+v", current)
	}
}

func TestTheProjectEndpointComesFromTheBaseURL(t *testing.T) {
	for base, want := range map[string]string{
		"https://resource-a.services.ai.azure.com/api/projects/project-a":           "https://resource-a.services.ai.azure.com/api/projects/project-a",
		"https://resource-a.services.ai.azure.com/api/projects/project-a/openai/v1": "https://resource-a.services.ai.azure.com/api/projects/project-a",
		"https://resource-a.services.ai.azure.com/openai/v1":                        "https://resource-a.services.ai.azure.com/api/projects/_project",
		"https://resource-a.openai.azure.com/openai/v1":                             "",
	} {
		if got := projectEndpoint(base); got != want {
			t.Errorf("%s gives the project endpoint %q, want %q", base, got, want)
		}
	}
}

func TestTheCredentialGoesInTheHeaderItsKindTakes(t *testing.T) {
	keyed, _ := credential(provider.Route{APIKey: "key-a", Auth: provider.AuthAPIKey})
	if keyed["api-key"] != "key-a" || keyed["Authorization"] != "" {
		t.Errorf("an API key is sent as %v", keyed)
	}
	token, _ := credential(provider.Route{APIKey: "token-a", Auth: provider.AuthOAuth})
	if token["Authorization"] != "Bearer token-a" {
		t.Errorf("an Entra token is sent as %v", token)
	}
	if _, ok := credential(provider.Route{}); ok {
		t.Error("a route without a credential lists deployments")
	}
}
