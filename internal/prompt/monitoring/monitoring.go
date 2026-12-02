package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/prompt"
)

// Happening of each finding of the scanner of injected instructions in text the agent read
const flagged = "icebath.prompt.injection"

// Kinds of text and what icebath did, the values the labels of a finding take
var (
	sources = []string{prompt.SourceTool, prompt.SourceContext, prompt.SourceMemory, prompt.SourceSchedule, prompt.SourceProject}
	dids    = []string{prompt.DidFence, prompt.DidRemove, prompt.DidRefuse, prompt.DidKeep}
)

// What the scanner measures: its findings by the kind of text and what icebath did, never the text, what it came from or the session
type measures struct{}

// The prompt host's hearer that tells monitoring of each finding as it is reported
type hearing struct {
	host *monitoring.Monitoring
}

func Register(host *monitoring.Monitoring, pm *prompt.Prompt) {
	host.Register(measures{})
	pm.Register(hearing{host: host})
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: flagged, About: "The scanner found injected instructions in text the agent read",
		Severity: monitoring.Warning, Labels: []monitoring.Label{{Name: "source", Values: sources}, {Name: "did", Values: dids},
			{Name: "profile", Opaque: true}}}}
}

func (measures) Metrics() []monitoring.Metric {
	return []monitoring.Metric{{Name: "icebath.prompt.injections", About: "Findings of injected instructions in text the agent read, by its kind " +
		"and what was done", Unit: "{finding}", Kind: monitoring.Counter, Labels: []monitoring.Label{{Name: "source", Values: sources},
		{Name: "did", Values: dids}}, From: flagged}}
}

func (hearing) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) { return nil, nil }

func (h hearing) Heard(_ context.Context, found prompt.Found) {
	h.host.Tell(monitoring.Event{Name: flagged, Labels: map[string]string{"source": found.Source, "did": found.Did, "profile": found.Profile}})
}
