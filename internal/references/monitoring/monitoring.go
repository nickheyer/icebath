package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/references"
)

// Event names for reference expansion outcomes.
const (
	expanded  = "icebath.references.expanded"
	reference = "icebath.references.reference"
)

var (
	// Built-in prefix names tracked explicitly; plugin prefixes map to "other".
	kinds = []string{"diff", "staged", "file", "folder", "git", "url"}
	// Outcome label values for messages and individual references.
	sent     = []string{"sent", "refused"}
	attached = []string{"attached", "failed"}
)

type measures struct{}

// Register adds reference expansion metrics and event observers.
func Register(host *monitoring.Monitoring, rf *references.References) {
	host.Register(measures{})
	rf.Observing(func(said references.Expanded) {
		outcome := "sent"
		if said.Refused {
			outcome = "refused"
		}
		host.Tell(monitoring.Event{Name: expanded, Labels: map[string]string{"outcome": outcome},
			Values: map[string]float64{"tokens": float64(said.Tokens), "references": float64(len(said.Attached) + len(said.Failed))}})
		for _, kind := range said.Attached {
			host.Tell(monitoring.Event{Name: reference, Labels: map[string]string{"kind": kind, "outcome": "attached"}})
		}
		for _, kind := range said.Failed {
			host.Tell(monitoring.Event{Name: reference, Labels: map[string]string{"kind": kind, "outcome": "failed"}})
		}
	})
}

func (measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.references.messages", About: "Messages with expanded @ references, by outcome", Unit: "{message}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: sent}}, From: expanded},
		{Name: "icebath.references.references", About: "Message references by prefix and attachment outcome", Unit: "{reference}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "kind", Values: kinds}, {Name: "outcome", Values: attached}},
			From: reference},
		{Name: "icebath.references.tokens", About: "Tokens attached by message references", Unit: "{token}", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{{Name: "outcome", Values: sent}}, From: expanded, Value: "tokens",
			Bounds: []float64{100, 500, 1000, 5000, 10000, 25000, 50000, 100000, 250000}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: expanded, About: "A message's @ references were expanded", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "outcome", Values: sent}}, Values: []string{"tokens", "references"}},
		{Name: reference, About: "An @ reference in a message attached its target or failed", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "kind", Values: kinds}, {Name: "outcome", Values: attached}}},
	}
}
