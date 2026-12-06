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
	"gemini-4-hydrogen-high":{"displayName":"Gemini 4 Hydrogen (High)","model":"MODEL_H_HIGH","maxTokens":1048576,"maxOutputTokens":65536,
		"supportsImages":true,"supportsThinking":true,"quotaInfo":{"remainingFraction":0.6,"resetTime":"2026-12-06T00:00:00Z"}},
	"gemini-4-hydrogen-xhigh":{"displayName":"Gemini 4 Hydrogen (XHigh)","model":"MODEL_H_XHIGH","maxTokens":1048576,"maxOutputTokens":65536,
		"supportsImages":true,"supportsThinking":true,"quotaInfo":{"remainingFraction":0.4,"resetTime":"2026-12-07T00:00:00Z"}},
	"gemini-3-flash":{"displayName":"Gemini 3 Flash","model":"MODEL_FLASH","maxTokens":1048576,"maxOutputTokens":65536,"supportsThinking":true},
	"claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6","maxTokens":200000,"maxOutputTokens":64000,"supportsThinking":true},
	"gemini-internal":{"displayName":"Internal","maxTokens":1,"maxOutputTokens":1,"isInternal":true},
	"gemini-3.1-flash-image":{"displayName":"Flash Image","maxTokens":65536,"maxOutputTokens":32768}},
	"groupedModels":{"gemini-4-hydrogen":{"supportedThinkingLevels":[{"thinkingSuffix":"xhigh"},{"thinkingSuffix":"high"},{"thinkingSuffix":"low"}]}},
	"agentModelSorts":[{"groups":[{"modelIds":["claude-sonnet-4-6","gemini-4-hydrogen-xhigh"]}]}]}`

func catalog(t *testing.T) []provider.Facts {
	t.Helper()
	var payload map[string]any
	if err := json.Unmarshal([]byte(listing), &payload); err != nil {
		t.Fatal(err)
	}
	return Catalog(payload)
}

func TestTheListingGroupsVariantsUnderOneModel(t *testing.T) {
	rows := catalog(t)
	ids := []string{}
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	want := []string{"claude-sonnet-4-6", "gemini-4-hydrogen", "gemini-3-flash", "gemini-3.1-flash-image"}
	if len(ids) != len(want) {
		t.Fatalf("the models listed are %v, not %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("the models listed are %v, not %v", ids, want)
		}
	}
	hydrogen := rows[1]
	if hydrogen.Title != "Gemini 4 Hydrogen" || hydrogen.Reasoning.Default != "high" || len(hydrogen.Reasoning.Efforts) != 2 ||
		hydrogen.Reasoning.Efforts[0] != "high" || hydrogen.Window != 1048576 || hydrogen.Rank != 2 || hydrogen.Default {
		t.Errorf("the group is %+v", hydrogen)
	}
	if got := Variant(hydrogen, "gemini-4-hydrogen", "xhigh"); got != "gemini-4-hydrogen-xhigh" {
		t.Errorf("xhigh is sent as %s", got)
	}
	if got := Variant(hydrogen, "gemini-4-hydrogen", "minimal"); got != "gemini-4-hydrogen-high" {
		t.Errorf("an effort it has no variant of is sent as %s", got)
	}
	if got := Enum(hydrogen, "gemini-4-hydrogen-xhigh"); got != "MODEL_H_XHIGH" {
		t.Errorf("the enum is %q", got)
	}
	left, resets, ok := Remaining(hydrogen)
	if !ok || left != 0.4 || !resets.Equal(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the quota left is %v until %v, %v", left, resets, ok)
	}
	if claude := rows[0]; !claude.Default || claude.Vendor != "anthropic" || !claude.Reasoning.Budget {
		t.Errorf("Claude is %+v", claude)
	}
	if flash := rows[2]; Variant(flash, "gemini-3-flash", "high") != "gemini-3-flash" || len(flash.Reasoning.Efforts) != 4 {
		t.Errorf("a model of no group is %+v", flash)
	}
	if image := rows[3]; image.Kind != "image" {
		t.Errorf("an image model is %+v", image)
	}
}

func TestAnAccountWhoseListingCantBeReadListsWhatAntigravityServes(t *testing.T) {
	rows, ok := lister{}.List(context.Background(), &models.Env{Route: provider.Route{Spec: antigravityconfig.Name}})
	if !ok || len(rows) != len(served) || !rows[0].Default {
		t.Fatalf("the list is %+v", rows)
	}
	for _, row := range rows {
		if row.ID == "gpt-oss-120b" && Variant(row, row.ID, "") != "gpt-oss-120b-medium" {
			t.Errorf("GPT-OSS is sent as %s", Variant(row, row.ID, ""))
		}
	}
}
