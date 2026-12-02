package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	agenttools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/tools"
)

// Name of the event of a hint of a folder given or held back
const hint = "icebath.agent.hint"

// What came of a hint
var hintOutcomes = []string{agenttools.OutcomeGiven, agenttools.OutcomeBlocked, agenttools.OutcomeCut, agenttools.OutcomeRepeated}

// What the hints of the folders the agent's work first enters measure: each hint by what came of it, told as an event as it happens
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
		{Name: "icebath.agent.hints", About: "Instruction files of folders the agent's tools first entered, by what came of them", Unit: "{hint}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: hintOutcomes}}, From: hint},
	}
}

func (hints) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: hint, About: "The instruction file of a folder a tool first entered was given to the agent, or held back", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "outcome", Values: hintOutcomes}}},
	}
}
