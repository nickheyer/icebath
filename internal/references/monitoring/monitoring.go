package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/references"
)

// Names of the events of a message whose references were expanded and of each of its references
const (
	expanded  = "icebath.references.expanded"
	reference = "icebath.references.reference"
)

var (
	// Prefixes counted by name, the built-in ones; a plugin's is counted as other
	kinds = []string{"diff", "staged", "file", "folder", "git", "url"}
	// What became of a message, and of one reference
	sent     = []string{"sent", "refused"}
	attached = []string{"attached", "failed"}
)

type measures struct{}

// What the references of messages measure: the messages that held them by whether they were sent, the references by prefix and by
// whether they attached, and the tokens a message attached; each message and each of its references told as an event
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
		{Name: "icebath.references.messages", About: "Messages whose @ references were expanded, by whether they were sent", Unit: "{message}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "outcome", Values: sent}}, From: expanded},
		{Name: "icebath.references.references", About: "References of messages by prefix and by whether they attached", Unit: "{reference}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "kind", Values: kinds}, {Name: "outcome", Values: attached}},
			From: reference},
		{Name: "icebath.references.tokens", About: "Tokens the references of a message attached", Unit: "{token}", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{{Name: "outcome", Values: sent}}, From: expanded, Value: "tokens",
			Bounds: []float64{100, 500, 1000, 5000, 10000, 25000, 50000, 100000, 250000}},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: expanded, About: "The @ references of a message were expanded", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "outcome", Values: sent}}, Values: []string{"tokens", "references"}},
		{Name: reference, About: "One @ reference of a message attached what it names or failed to", Severity: monitoring.Info,
			Labels: []monitoring.Label{{Name: "kind", Values: kinds}, {Name: "outcome", Values: attached}}},
	}
}
