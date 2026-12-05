package models

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/models"
)

func items(t *testing.T, raw string) []any {
	t.Helper()
	var reply struct {
		Data []any `json:"data"`
	}
	if err := json.Unmarshal([]byte(raw), &reply); err != nil {
		t.Fatal(err)
	}
	return reply.Data
}

const fixture = `{"data": [
	{"id": "vendor/model-a", "name": "Vendor: Model A", "created": 1767225600, "context_length": 200000,
	 "architecture": {"input_modalities": ["text", "image"], "output_modalities": ["text"], "tokenizer": "Other"},
	 "top_provider": {"is_moderated": true, "context_length": 200000, "max_completion_tokens": 64000},
	 "pricing": {"prompt": "0.000003", "completion": "0.000015", "input_cache_read": "0.0000003", "web_search": "0.01",
	  "internal_reasoning": "0.000015"},
	 "supported_parameters": ["tools", "temperature", "reasoning", "structured_outputs"],
	 "opencode": {"variants": {"none": {"reasoning": {"enabled": false, "effort": "none"}}},
	  "reasoning_options": [{"type": "effort", "values": ["low", "medium", "high"]}]},
	 "inference_provider_ids": ["host-one"], "preferredIndex": 0, "isFree": false, "mayTrainOnYourPrompts": false},
	{"id": "~vendor/model-latest", "alias_target": "vendor/model-a", "pricing": {"prompt": "0.000003", "completion": "0.000015"},
	 "retires_on": "2027-01-31", "mayTrainOnYourPrompts": true},
	{"id": "router/auto", "pricing": {"prompt": "-1", "completion": "-1"}, "autoRouting": {"models": ["vendor/model-a"]}},
	{"id": "vendor/model-free", "isFree": true, "pricing": {"prompt": "0", "completion": "0"}}
]}`

// The gateway's listing gives each model's order, alias, retirement, training mark, reasoning options and prices.
func TestReadKiloListing(t *testing.T) {
	rows := models.Rows(items(t, fixture), Read)
	if len(rows) != 4 {
		t.Fatalf("rows = %+v", rows)
	}
	a := rows[0]
	if a.Rank != 1 || a.Window != 200000 || a.MaxOutput != 64000 || a.Price == nil || a.Price.Input != "3" || a.Price.Output != "15" {
		t.Fatalf("model-a = %+v, price %+v", a, a.Price)
	}
	if !slices.Equal(a.Reasoning.Efforts, []string{"low", "medium", "high"}) || !a.Reasoning.Toggle || !a.Reasoning.Takes {
		t.Fatalf("model-a reasoning = %+v", a.Reasoning)
	}
	if a.Extra[ExtraTrains] != false || a.Extra[ExtraModerated] != true || a.Extra[ExtraTokenizer] != "Other" ||
		a.Extra[ExtraSearchPrice] != 0.01 || a.Extra[ExtraReasoningPrice] != "15" {
		t.Fatalf("model-a extra = %v", a.Extra)
	}
	latest := rows[1]
	if latest.Canonical != "vendor/model-a" || !latest.Deprecated || latest.Extra[ExtraRetires] != "2027-01-31" || latest.Extra[ExtraTrains] != true {
		t.Fatalf("model-latest = %+v", latest)
	}
	if auto := rows[2]; auto.Price != nil || !slices.Equal(auto.Extra[ExtraRoutes].([]string), []string{"vendor/model-a"}) {
		t.Fatalf("auto = %+v", auto)
	}
	if free := rows[3]; free.Price == nil || free.Price.Input != "0" || free.Price.Output != "0" {
		t.Fatalf("free = %+v", free.Price)
	}
}
