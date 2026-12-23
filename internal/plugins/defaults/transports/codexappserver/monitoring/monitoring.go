package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	codexapptransport "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
)

// Event names emitted for Codex app telemetry.
const (
	turned = "icebath.codexapp.turn"
	exited = "icebath.codexapp.exited"
)

// Turn outcome labels.
var outcomes = []string{"completed", "interrupted", "failed", "tools"}

type measures struct {
	codex *codexapptransport.Codex
}

// Register registers Codex app metrics and forwards turn/exit events to the monitoring host.
func Register(registry *monitoring.Registry, codex *codexapptransport.Codex) {
	registry.Register(measures{codex: codex})
	codex.Telling(func(event codexapptransport.Event) {
		host := registry.Host()
		if host == nil {
			return
		}
		told := monitoring.Event{Labels: map[string]string{"profile": event.Profile}, Cause: monitoring.Classify(event.Failure)}
		switch event.Kind {
		case codexapptransport.Turned:
			told.Name = turned
			told.Labels["outcome"] = event.Outcome
			told.Values = map[string]float64{"duration": event.Seconds}
		case codexapptransport.Exited:
			told.Name = exited
			if told.Cause == "" {
				told.Cause = monitoring.Unknown
			}
		default:
			return
		}
		host.Tell(told)
	})
}

func (m measures) Metrics() []monitoring.Metric {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	outcome := monitoring.Label{Name: "outcome", Values: outcomes}
	return []monitoring.Metric{
		{Name: "icebath.codexapp.servers", About: "Running Codex app server processes", Unit: "{process}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.codex.Running())}}
			}},
		{Name: "icebath.codexapp.turns", About: "Completed Codex turns by outcome", Unit: "{turn}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, outcome}, From: turned},
		{Name: "icebath.codexapp.turn.duration", About: "Codex turn duration in seconds", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{outcome}, From: turned, Value: "duration"},
		{Name: "icebath.codexapp.exits", About: "Unexpected Codex app server exits", Unit: "{process}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, {Name: monitoring.CauseLabel, Values: monitoring.Causes}}, From: exited},
	}
}

func (measures) Happenings() []monitoring.Happening {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Happening{
		{Name: turned, About: "Codex turn ended", Severity: monitoring.Info,
			Labels: []monitoring.Label{profile, {Name: "outcome", Values: outcomes}}, Values: []string{"duration"}},
		{Name: exited, About: "Codex app server exited unexpectedly", Severity: monitoring.Warning, Labels: []monitoring.Label{profile}},
	}
}
