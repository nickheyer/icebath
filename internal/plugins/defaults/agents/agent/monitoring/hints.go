package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	agenttools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/tools"
)

// Event name for folder instruction hint delivery.
const hint = "icebath.agent.hint"

// Possible outcomes for a folder instruction hint.
var hintOutcomes = []string{agenttools.OutcomeGiven, agenttools.OutcomeBlocked, agenttools.OutcomeCut, agenttools.OutcomeRepeated}

// Metrics and events tracking instruction hints loaded when tools first enter a directory.
type hints struct{}

func hinted(registry *monitoring.Registry, given *agenttools.Hints) {
	registry.Register(hints{})
	given.Telling(func(outcome string) {
		if host := registry.Host(); host != nil {
			host.Tell(monitoring.Event{Name: hint, Labels: map[string]string{"outcome": outcome}})
		}
	})
}

func (hints) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.agent.hints", About: "Instruction files discovered when tools first enter a directory, by outcome", Unit: "{hint}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: hintOutcomes}}, From: hint},
	}
}

func (hints) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: hint, About: "An instruction file in a newly entered directory was delivered or withheld", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "outcome", Values: hintOutcomes}}},
	}
}
