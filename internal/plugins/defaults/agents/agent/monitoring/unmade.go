package monitoring

import (
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/server"
)

// Name of the event of a reply footed with the edits of its turn that failed
const footed = "icebath.agent.edits.unmade"

// What the edits that failed and were never made good measure: each reply footed with them, and the files, told as an event as it happens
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
		{Name: "icebath.agent.edits.unmade", About: "Replies that ended with edits of files that failed and were never made good", Unit: "{reply}",
			Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, From: footed},
		{Name: "icebath.agent.edits.unmade.files", About: "Files whose edits failed in a reply and were never made good", Unit: "{file}",
			Kind: monitoring.Histogram, From: footed, Value: "files", Bounds: []float64{1, 2, 3, 5, 10, 20}},
	}
}

func (unmade) Happenings() []monitoring.Happening {
	return []monitoring.Happening{
		{Name: footed, About: "A reply ended with edits of files that failed and were never made good", Severity: monitoring.Warning,
			Labels: []monitoring.Label{{Name: "profile", Opaque: true}}, Values: []string{"files"}},
	}
}
