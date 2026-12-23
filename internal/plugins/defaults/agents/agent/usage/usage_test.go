package usage

import (
	"testing"

	"google.golang.org/protobuf/proto"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Verify that Split clones own counters intact and excludes voice chat and tokenless entries from helper totals.
func TestSplitTakesNothingOffTheOwnCounters(t *testing.T) {
	own := &sessionsv1.Usage{Input: 100, Output: 10, CacheRead: 40, CacheWrite: 5, Reasoning: 3, ApiCalls: 4, EstimatedCost: 0.75,
		ActualCost: 0.5, CostStatus: "estimated", CostSource: "table", PricingVersion: "v1", Tier: "fast", Mode: "subscription_included"}
	compression := &sessionsv1.Usage{Input: 30, Output: 6, ApiCalls: 2, EstimatedCost: 0.02}
	vision := &sessionsv1.Usage{Input: 12, CacheRead: 4, Output: 1, Reasoning: 1, ApiCalls: 1, EstimatedCost: 0.01, ActualCost: 0.01}
	helpers := map[string]*sessionsv1.Usage{
		"compression":          compression,
		"vision":               vision,
		speechconfig.VoiceChat: {Input: 20, Output: 2, ApiCalls: 1, EstimatedCost: 0.1},
		"subagent":             {EstimatedCost: 0.25, CostStatus: "estimated", CostSource: "subagent"},
		"title":                {},
	}
	got, byTask, aux := Split(own, helpers)
	if !proto.Equal(got, own) {
		t.Errorf("got own usage %v, want %v", got, own)
	}
	if got == own {
		t.Error("own usage must be cloned, not aliased")
	}
	if len(byTask) != 2 || byTask["compression"] != compression || byTask["vision"] != vision {
		t.Errorf("got helper tasks %v, want compression and vision only", byTask)
	}
	want := &sessionsv1.Usage{Input: 42, Output: 7, CacheRead: 4, Reasoning: 1, ApiCalls: 3, EstimatedCost: 0.03, ActualCost: 0.01}
	if aux.GetInput() != want.GetInput() || aux.GetOutput() != want.GetOutput() || aux.GetCacheRead() != want.GetCacheRead() ||
		aux.GetCacheWrite() != want.GetCacheWrite() || aux.GetReasoning() != want.GetReasoning() || aux.GetApiCalls() != want.GetApiCalls() ||
		!near(aux.GetEstimatedCost(), want.GetEstimatedCost()) || !near(aux.GetActualCost(), want.GetActualCost()) {
		t.Errorf("got helper total %v, want %v", aux, want)
	}
}

// Verify Split behavior when no helper usage is present.
func TestSplitWithoutHelpers(t *testing.T) {
	own := &sessionsv1.Usage{Input: 5, Output: 1, ApiCalls: 1}
	got, byTask, aux := Split(own, nil)
	if !proto.Equal(got, own) || len(byTask) != 0 || !Empty(aux) || aux.GetEstimatedCost() != 0 {
		t.Errorf("Split returned %v, %v, %v; want own counters, empty task map, and zero total", got, byTask, aux)
	}
	if got, _, _ := Split(nil, nil); !Empty(got) {
		t.Errorf("Split(nil, nil) returned non-empty %v", got)
	}
}

// Verify that reasoning-only usage counts as non-empty helper usage.
func TestReasoningTokensAloneAreUsage(t *testing.T) {
	thinking := &sessionsv1.Usage{Reasoning: 8}
	if Empty(thinking) {
		t.Fatal("Empty reported true for reasoning-only usage")
	}
	_, byTask, aux := Split(&sessionsv1.Usage{}, map[string]*sessionsv1.Usage{"planning": thinking})
	if byTask["planning"] != thinking || aux.GetReasoning() != 8 {
		t.Errorf("got reasoning-only helper task %v, total %v", byTask, aux)
	}
}

// near reports whether two dollar amounts match within floating-point rounding.
func near(a, b float64) bool {
	return a-b < 1e-12 && b-a < 1e-12
}
