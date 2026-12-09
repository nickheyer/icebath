// Arithmetic of the usage counters of sessions: what a session took since an earlier reading, and its own model calls apart from those of
// its helper models
package usage

import (
	"google.golang.org/protobuf/proto"

	speechconfig "github.com/nickheyer/icebath/v2/internal/speech/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// What now holds past before: each counter and cost less before's, the status, source and pricing of the cost those of now. All of now when
// before is nil
func Since(now, before *sessionsv1.Usage) *sessionsv1.Usage {
	return &sessionsv1.Usage{Input: now.GetInput() - before.GetInput(), Output: now.GetOutput() - before.GetOutput(),
		CacheRead: now.GetCacheRead() - before.GetCacheRead(), CacheWrite: now.GetCacheWrite() - before.GetCacheWrite(),
		Reasoning: now.GetReasoning() - before.GetReasoning(), ApiCalls: now.GetApiCalls() - before.GetApiCalls(),
		EstimatedCost: now.GetEstimatedCost() - before.GetEstimatedCost(), ActualCost: now.GetActualCost() - before.GetActualCost(),
		CostStatus: now.GetCostStatus(), CostSource: now.GetCostSource(), PricingVersion: now.GetPricingVersion()}
}

// Every counter and cost of the usages added up, the status, source and pricing of the cost those of the first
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

// Whether the usage counts nothing
func Empty(used *sessionsv1.Usage) bool {
	return used.GetApiCalls() == 0 && used.GetInput()+used.GetOutput()+used.GetCacheRead()+used.GetCacheWrite()+used.GetReasoning() == 0
}

// A session's usage split by who made the calls: its own model calls, a copy of the session's own counters with every field as they hold
// it. What each task of the helper models took, and the helpers' together. The session's own counters leave every helper call out, as the
// store keeps them, so nothing is taken off them. Among the tasks, those the session's own counters count are left out: the turns the voice
// mode model ran, and a task that took no call and no token, such as what the session's subagents cost it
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
