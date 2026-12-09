package usage

import (
	"testing"

	"google.golang.org/protobuf/proto"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The session's own counters are its own usage as they are, every field kept, since the store keeps every helper call off them. The helper
// tasks keep their usage and add up to the helpers' part, while the voice mode model's turns and a task with no call and no token, such as
// what the subagents cost, count among the session's own calls and stay out of the helpers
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
		t.Errorf("the session's own usage reads %v, want its counters %v", got, own)
	}
	if got == own {
		t.Error("the session's own usage is the counters' record itself, so a change to it would change the session")
	}
	if len(byTask) != 2 || byTask["compression"] != compression || byTask["vision"] != vision {
		t.Errorf("the helper tasks read %v, want compression and vision alone", byTask)
	}
	want := &sessionsv1.Usage{Input: 42, Output: 7, CacheRead: 4, Reasoning: 1, ApiCalls: 3, EstimatedCost: 0.03, ActualCost: 0.01}
	if aux.GetInput() != want.GetInput() || aux.GetOutput() != want.GetOutput() || aux.GetCacheRead() != want.GetCacheRead() ||
		aux.GetCacheWrite() != want.GetCacheWrite() || aux.GetReasoning() != want.GetReasoning() || aux.GetApiCalls() != want.GetApiCalls() ||
		!near(aux.GetEstimatedCost(), want.GetEstimatedCost()) || !near(aux.GetActualCost(), want.GetActualCost()) {
		t.Errorf("the helpers together read %v, want %v", aux, want)
	}
}

// A session whose helpers took nothing has its counters as its own usage and an empty helpers' part
func TestSplitWithoutHelpers(t *testing.T) {
	own := &sessionsv1.Usage{Input: 5, Output: 1, ApiCalls: 1}
	got, byTask, aux := Split(own, nil)
	if !proto.Equal(got, own) || len(byTask) != 0 || !Empty(aux) || aux.GetEstimatedCost() != 0 {
		t.Errorf("Split reads %v, %v, %v, want the counters, no task and nothing", got, byTask, aux)
	}
	if got, _, _ := Split(nil, nil); !Empty(got) {
		t.Errorf("Split of no usage reads %v, want nothing", got)
	}
}

// A usage that counts reasoning tokens alone counts something, so a helper task that took only reasoning tokens stays among the helpers,
// as the store's attribution row and a memory review's carried usage keep it
func TestReasoningTokensAloneAreUsage(t *testing.T) {
	thinking := &sessionsv1.Usage{Reasoning: 8}
	if Empty(thinking) {
		t.Fatal("a usage of reasoning tokens alone reads as nothing")
	}
	_, byTask, aux := Split(&sessionsv1.Usage{}, map[string]*sessionsv1.Usage{"planning": thinking})
	if byTask["planning"] != thinking || aux.GetReasoning() != 8 {
		t.Errorf("the helper task of reasoning tokens alone reads %v, the helpers together %v", byTask, aux)
	}
}

// near reports whether two sums of dollars differ by no more than their rounding
func near(a, b float64) bool {
	return a-b < 1e-12 && b-a < 1e-12
}
