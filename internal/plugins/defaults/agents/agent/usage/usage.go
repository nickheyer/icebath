// Package usage provides arithmetic and attribution helpers for session token and cost counters.
package usage

import (
	"google.golang.org/protobuf/proto"

	speechconfig "github.com/lotekrelay/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Since returns the usage delta between before and now, preserving now's cost metadata.
func Since(now, before *sessionsv1.Usage) *sessionsv1.Usage {
	return &sessionsv1.Usage{Input: now.GetInput() - before.GetInput(), Output: now.GetOutput() - before.GetOutput(),
		CacheRead: now.GetCacheRead() - before.GetCacheRead(), CacheWrite: now.GetCacheWrite() - before.GetCacheWrite(),
		Reasoning: now.GetReasoning() - before.GetReasoning(), ApiCalls: now.GetApiCalls() - before.GetApiCalls(),
		EstimatedCost: now.GetEstimatedCost() - before.GetEstimatedCost(), ActualCost: now.GetActualCost() - before.GetActualCost(),
		CostStatus: now.GetCostStatus(), CostSource: now.GetCostSource(), PricingVersion: now.GetPricingVersion()}
}

// Sum adds all usage counters and costs, preserving the cost metadata of first.
func Sum(first *sessionsv1.Usage, rest ...*sessionsv1.Usage) *sessionsv1.Usage {
	out := Since(first, nil)
	for _, used := range rest {
		out.Input += used.GetInput()
		out.Output += used.GetOutput()
		out.CacheRead += used.GetCacheRead()
		out.CacheWrite += used.GetCacheWrite()
		out.Reasoning += used.GetReasoning()
		out.ApiCalls += used.GetApiCalls()
		out.EstimatedCost += used.GetEstimatedCost()
		out.ActualCost += used.GetActualCost()
	}
	return out
}

// Empty reports whether all token and API call counters are zero.
func Empty(used *sessionsv1.Usage) bool {
	return used.GetApiCalls() == 0 && used.GetInput()+used.GetOutput()+used.GetCacheRead()+used.GetCacheWrite()+used.GetReasoning() == 0
}

// Split separates a session's own usage from non-empty auxiliary helper tasks, excluding voice chat and cost-only entries.
func Split(own *sessionsv1.Usage, helpers map[string]*sessionsv1.Usage) (*sessionsv1.Usage, map[string]*sessionsv1.Usage, *sessionsv1.Usage) {
	byTask := map[string]*sessionsv1.Usage{}
	aux := &sessionsv1.Usage{}
	for task, used := range helpers {
		if task == speechconfig.VoiceChat || Empty(used) {
			continue
		}
		byTask[task] = used
		aux = Sum(aux, used)
	}
	mine := &sessionsv1.Usage{}
	if own != nil {
		mine = proto.Clone(own).(*sessionsv1.Usage)
	}
	return mine, byTask, aux
}
