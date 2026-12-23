package monitoring

import (
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Event name for replies ending with unresolved failed file edits.
const footed = "icebath.agent.edits.unmade"

// Metrics and events tracking replies that ended with unresolved failed edits.
type unmade struct{}

func footing(registry *monitoring.Registry, agent *server.Agent) {
	registry.Register(unmade{})
	agent.Footing(func(f server.Footed) {
		if host := registry.Host(); host != nil {
			host.Tell(monitoring.Event{Name: footed, Labels: map[string]string{"profile": f.Profile},
				Values: map[string]float64{"files": float64(f.Files)}})
		}
	})
}

func (unmade) Metrics() []monitoring.Metric {
	return []monitoring.Metric{
		{Name: "icebath.agent.edits.unmade", About: "Replies ending with unresolved failed file edits", Unit: "{reply}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, From: footed},
		{Name: "icebath.agent.edits.unmade.files", About: "Files with failed edits that remained unresolved at reply end", Unit: "{file}",
			Kind: monitoring.Histogram, From: footed, Value: "files", Bounds: []float64{1, 2, 3, 5, 10, 20}},
	}
}

func (unmade) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: footed, About: "A reply ended with unresolved failed file edits", Severity: monitoring.Warning,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, Values: []string{"files"}},
	}
}
