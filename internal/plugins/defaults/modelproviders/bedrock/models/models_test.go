package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// decoded decodes a reply fixture into the value.
func decoded[T any](t *testing.T, reply string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(reply), &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestTheListingsGiveEveryStatedFact(t *testing.T) {
	foundations := decoded[struct {
		ModelSummaries []foundation `json:"modelSummaries"`
	}](t, `{"modelSummaries": [
		{"modelArn": "arn:aws:bedrock:us-east-1::foundation-model/vendor.model-a-v1:0", "modelId": "vendor.model-a-v1:0",
		 "modelName": "Model A", "providerName": "Vendor", "inputModalities": ["TEXT", "IMAGE"], "outputModalities": ["TEXT"],
		 "responseStreamingSupported": true, "inferenceTypesSupported": ["ON_DEMAND"], "customizationsSupported": ["FINE_TUNING"],
		 "modelLifecycle": {"status": "ACTIVE", "startOfLifeTime": "2026-03-01T00:00:00Z"}},
		{"modelArn": "arn:aws:bedrock:us-east-1::foundation-model/maker.model-b-v2:0", "modelId": "maker.model-b-v2:0",
		 "modelName": "Model B", "providerName": "Anthropic", "inputModalities": ["TEXT"], "outputModalities": ["TEXT"],
		 "responseStreamingSupported": true, "inferenceTypesSupported": ["INFERENCE_PROFILE"],
		 "modelLifecycle": {"status": "LEGACY", "legacyTime": 1780000000}},
		{"modelId": "vendor.embed-c-v1", "modelName": "Embed C", "providerName": "Vendor", "inputModalities": ["TEXT"],
		 "outputModalities": ["EMBEDDING"], "inferenceTypesSupported": ["ON_DEMAND"], "modelLifecycle": {"status": "ACTIVE"}}
	]}`).ModelSummaries
	profiles := decoded[struct {
		Summaries []profile `json:"inferenceProfileSummaries"`
	}](t, `{"inferenceProfileSummaries": [
		{"inferenceProfileArn": "arn:aws:bedrock:us-east-1:111122223333:inference-profile/us.maker.model-b-v2:0",
		 "inferenceProfileId": "us.maker.model-b-v2:0", "inferenceProfileName": "US Model B", "description": "Routes requests to Model B",
		 "status": "ACTIVE", "type": "SYSTEM_DEFINED", "createdAt": "2026-04-01T00:00:00Z",
		 "models": [{"modelArn": "arn:aws:bedrock:us-east-1::foundation-model/maker.model-b-v2:0"},
		            {"modelArn": "arn:aws:bedrock:us-west-2::foundation-model/maker.model-b-v2:0"}]}
	]}`).Summaries
	mantle := decoded[map[string]any](t, `{"object": "list", "data": [
		{"id": "vendor.model-a-v1:0", "object": "model", "created": 1780000000, "owned_by": "vendor"},
		{"id": "maker.model-d", "object": "model", "created": 1790000000, "owned_by": "maker"}
	]}`)["data"].([]any)
	rows := rowsOf(replies{foundations: foundations, profiles: profiles, mantle: []mantleListing{{Path: "/v1", Items: mantle}}, read: true})
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	want := []string{"vendor.model-a-v1:0", "maker.model-b-v2:0", "vendor.embed-c-v1", "us.maker.model-b-v2:0", "maker.model-d"}
	if !slices.Equal(ids, want) {
		t.Fatalf("the rows are %v, want %v in Bedrock's own order", ids, want)
	}
	a := rows[0]
	if a.Title != "Model A" || a.Vendor != "Vendor" || a.Kind != "chat" || !a.Takes("image") || a.Hidden || a.Deprecated ||
		a.Released.Format("2006-01-02") != "2026-03-01" || a.Extra[extraMantlePath] != "/v1" {
		t.Errorf("the first foundation model reads as %+v", a)
	}
	if !slices.Equal(a.APIs, []provider.APIMode{provider.ModeBedrockConverse, provider.ModeCodexResponses}) {
		t.Errorf("a model both listings list is served over %v", a.APIs)
	}
	b := rows[1]
	if !b.Hidden || !b.Deprecated || !slices.Equal(b.APIs, []provider.APIMode{provider.ModeAnthropicMessages}) || b.Extra[extraLegacy] == nil {
		t.Errorf("a legacy model served only through profiles, of the vendor whose API is Anthropic Messages, reads as %+v", b)
	}
	if c := rows[2]; c.Kind != "embedding" || c.Chat() || c.APIs != nil {
		t.Errorf("an embedding model reads as %+v", c)
	}
	p := rows[3]
	if p.Title != "US Model B" || p.Hidden || p.Vendor != "Anthropic" || p.Kind != "chat" || p.Canonical != "maker.model-b-v2:0" ||
		!slices.Equal(p.APIs, []provider.APIMode{provider.ModeAnthropicMessages}) || p.Extra[extraProfileType] != "SYSTEM_DEFINED" ||
		p.Extra["model_name"] != "Model B" || len(p.Extra[extraProfiled].([]string)) != 2 {
		t.Errorf("the inference profile reads as %+v", p)
	}
	d := rows[4]
	if d.Vendor != "maker" || d.Released.IsZero() || !slices.Equal(d.APIs, []provider.APIMode{provider.ModeCodexResponses}) {
		t.Errorf("a model only Mantle lists reads as %+v", d)
	}
}

func TestAProfileOfAnUnlistedModelNamesItsModel(t *testing.T) {
	row := profileRow(profile{InferenceProfileID: "eu.vendor.model-e", Status: "ACTIVE",
		Models: []struct {
			ModelArn string `json:"modelArn"`
		}{{ModelArn: "arn:aws:bedrock:eu-west-1::foundation-model/vendor.model-e"}}}, nil, map[string]int{})
	if row.Canonical != "vendor.model-e" || row.Vendor != "" || row.APIs != nil {
		t.Errorf("the profile reads as %+v", row)
	}
}

func TestTimestampsReadInEitherForm(t *testing.T) {
	for _, stated := range []any{float64(1780000000), "2026-05-28T20:26:40Z", "2026-05-28T20:26:40.000+0000"} {
		if at := moment(stated); at.IsZero() || at.Year() != 2026 {
			t.Errorf("%v reads as %v", stated, at)
		}
	}
	if !moment(true).IsZero() || !moment("soon").IsZero() {
		t.Error("a value that is not a timestamp reads as a time")
	}
}
