package models

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/models"
	antigravityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/antigravity/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

const listing = `{"models":{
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

// Kinds the tests know by name: the own kind of the maker the listing states for model-c speaks the Anthropic Messages API
func kind(name string) (provider.Spec, bool) {
	if name == "maker" {
		return provider.Spec{Name: name, Mode: provider.ModeAnthropicMessages}, true
	}
	return provider.Spec{}, false
}

func catalog(t *testing.T) []provider.Facts {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(listing), &payload); err != nil {
		t.Fatal(err)
	}
	return Catalog(payload, kind)
}

func TestTheListingGroupsVariantsUnderOneModel(t *testing.T) {
	rows := catalog(t)
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	want := []string{"model-c", "model-a", "model-b", "model-d"}
	if len(ids) != len(want) {
		t.Fatalf("the models listed are %v, not %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("the models listed are %v, not %v", ids, want)
		}
	}
	grouped := rows[1]
	if grouped.Title != "Model A" || grouped.Reasoning.Default != "high" || len(grouped.Reasoning.Efforts) != 2 ||
		grouped.Reasoning.Efforts[0] != "high" || grouped.Window != 1048576 || grouped.Rank != 2 || grouped.Default {
		t.Errorf("the group is %+v", grouped)
	}
	if got := Variant(grouped, "model-a", "xhigh"); got != "model-a-xhigh" {
		t.Errorf("xhigh is sent as %s", got)
	}
	if got := Variant(grouped, "model-a", "minimal"); got != "model-a-high" {
		t.Errorf("an effort it has no variant of is sent as %s", got)
	}
	if got := Enum(grouped, "model-a-xhigh"); got != "MODEL_A_XHIGH" {
		t.Errorf("the enum is %q", got)
	}
	left, resets, ok := Remaining(grouped)
	if !ok || left != 0.4 || !resets.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the quota left is %v until %v, %v", left, resets, ok)
	}
	// The maker the listing states decides how a model thinks: one whose own kind signs its thinking thinks with a budget
	if signed := rows[0]; !signed.Default || signed.Vendor != "maker" || !signed.Reasoning.Budget {
		t.Errorf("the model of a maker that signs its thinking is %+v", signed)
	}
	if plain := rows[2]; Variant(plain, "model-b", "high") != "model-b" || len(plain.Reasoning.Efforts) != 4 || plain.Vendor != "" {
		t.Errorf("a model of no group is %+v", plain)
	}
	if image := rows[3]; image.Kind != "image" {
		t.Errorf("an image model is %+v", image)
	}
}

func TestAnAccountWhoseListingCantBeReadListsNothing(t *testing.T) {
	rows, ok := lister{}.List(context.Background(), &models.Env{Route: provider.Route{Spec: antigravityconfig.Name}})
	if ok || len(rows) != 0 {
		t.Fatalf("the list is %+v", rows)
	}
}
