package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	codexapptransport "github.com/nickheyer/icebath/v2/internal/plugins/defaults/transports/codexappserver/transport"
)

// Names of the events of the Codex app
const (
	turned = "icebath.codexapp.turn"
	exited = "icebath.codexapp.exited"
)

// How a turn of Codex ends: done, cut short, failed, or handed to icebath's tools to run
var outcomes = []string{"completed", "interrupted", "failed", "tools"}

type measures struct {
	codex *codexapptransport.Codex
}

// What the Codex app measures of itself: the app servers running for sessions, the turns of Codex by how they ended and how long each
// took, and the app servers that ended by themselves. Each turn as it ends and each such end is told as an event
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
		{Name: "icebath.codexapp.servers", About: "App servers of Codex running for sessions", Unit: "{process}", Kind: monitoring.Gauge,
			Read: func(context.Context) []monitoring.Point {
				return []monitoring.Point{{Value: float64(m.codex.Running())}}
			}},
		{Name: "icebath.codexapp.turns", About: "Turns of Codex that ended, by how they ended", Unit: "{turn}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, outcome}, From: turned},
		{Name: "icebath.codexapp.turn.duration", About: "How long the turns of Codex took", Unit: "s", Kind: monitoring.Histogram,
			Labels: []monitoring.Label{outcome}, From: turned, Value: "duration"},
		{Name: "icebath.codexapp.exits", About: "App servers of Codex that ended by themselves", Unit: "{process}", Kind: monitoring.Counter,
			Labels: []monitoring.Label{profile, {Name: monitoring.CauseLabel, Values: monitoring.Causes}}, From: exited},
	}
}

func (measures) Happenings() []monitoring.Happening {
	profile := monitoring.Label{Name: "profile", Opaque: true}
	return []monitoring.Happening{
		{Name: turned, About: "A turn of Codex ended", Severity: monitoring.Info,
			Labels: []monitoring.Label{profile, {Name: "outcome", Values: outcomes}}, Values: []string{"duration"}},
		{Name: exited, About: "An app server of Codex ended by itself", Severity: monitoring.Warning, Labels: []monitoring.Label{profile}},
	}
}
