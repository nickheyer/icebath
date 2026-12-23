package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// flagged is the event name for prompt-injection scan findings.
const flagged = "icebath.prompt.injection"

// Allowed label values for threat source and action taken.
var (
	sources = []string{prompt.SourceTool, prompt.SourceContext, prompt.SourceMemory, prompt.SourceSchedule, prompt.SourceProject}
	dids    = []string{prompt.DidFence, prompt.DidRemove, prompt.DidRefuse, prompt.DidKeep}
)

// measures exposes prompt-injection metrics by source and action without logging content.
type measures struct{}

// hearing forwards prompt scan findings to monitoring events.
type hearing struct {
	host *monitoring.Monitoring
}

func Register(host *monitoring.Monitoring, pm *prompt.Prompt) {
	host.Register(measures{})
	pm.Register(hearing{host: host})
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: flagged, About: "Prompt-injection scanner detected suspicious instructions",
		Severity: monitoring.Warning, Labels: []monitoring.Label{{Name: "source", Values: sources}, {Name: "did", Values: dids},
			{Name: "profile", Opaque: true}}}}
}

func (measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.prompt.injections", About: "Prompt-injection findings by source and action",
		Unit: "{finding}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "source", Values: sources},
			{Name: "did", Values: dids}}, From: flagged}}
}

func (hearing) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) { return nil, nil }

func (h hearing) Heard(_ context.Context, found prompt.Found) {
	h.host.Tell(monitoring.Event{Name: flagged, Labels: map[string]string{"source": found.Source, "did": found.Did, "profile": found.Profile}})
}
