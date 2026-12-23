package monitoring

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

// Event name emitted when an extension host request finishes.
const request = "icebath.extensions.request"

type measures struct {
	config     *config.Config
	extensions *extensions.Extensions
}

// Register adds extension metrics (installed, running, updates) and host request event tracking.
func Register(host *monitoring.Monitoring, cfg *config.Config, ex *extensions.Extensions) {
	host.Register(measures{config: cfg, extensions: ex})
	ex.Answering(func(answered extensions.Answered) {
		event := monitoring.Event{Name: request, Labels: map[string]string{"request": answered.Request, "outcome": answered.Outcome,
			"profile": answered.Profile, "extension": answered.Extension}, Values: map[string]float64{"duration": answered.Took.Seconds()}}
		switch answered.Outcome {
		case extensions.AnswerTimeout:
			event.Cause = monitoring.Timeout
		case extensions.AnswerDenied:
			event.Cause = monitoring.Refused
		case extensions.AnswerLimited:
			event.Cause = monitoring.RateLimited
		case extensions.AnswerCancelled:
			event.Cause = monitoring.Interrupted
		case extensions.AnswerUnknown:
			event.Cause = monitoring.NotFound
		}
		host.Tell(event)
	})
}

// each evaluates an integer metric per configured profile.
func (m measures) each(read func(cfg *config.Config) int) func(ctx context.Context) []monitoring.Point {
	return func(context.Context) []monitoring.Point {
		names, err := profile.Names(m.config)
		if err != nil {
			return nil
		}
		var out []monitoring.Point
		for _, name := range names {
			out = append(out, monitoring.Point{Labels: map[string]string{"profile": name}, Value: float64(read(m.config.In(name)))})
		}
		return out
	}
}

func (m measures) Metrics() []monitoring.Metric {
	profiled := []monitoring.Label{{Name: "profile", Opaque: true}}
	asked := []monitoring.Label{{Name: "request"}, {Name: "outcome", Values: extensions.AnswerOutcomes}}
	return []monitoring.Metric{
		{Name: "icebath.extensions.installed", About: "Installed extensions per profile", Unit: "{extension}", Kind: monitoring.Gauge,
			Labels: profiled, Read: m.each(func(cfg *config.Config) int { return len(m.extensions.Installed(cfg)) })},
		{Name: "icebath.extensions.running", About: "Running extensions in this icebath instance", Unit: "{extension}", Kind: monitoring.Gauge,
			Labels: profiled, Read: m.each(func(cfg *config.Config) int { return len(m.extensions.Running(cfg.Profile())) })},
		{Name: "icebath.extensions.updates", About: "Extensions with an available update", Unit: "{extension}", Kind: monitoring.Gauge,
			Labels: profiled, Read: m.each(func(cfg *config.Config) int { return len(m.extensions.Updates(cfg)) })},
		{Name: "icebath.extensions.requests", About: "Host requests from extension code to icebath, by request and outcome",
			Unit: "{request}", Kind: monitoring.Counter, Labels: asked, From: request},
		{Name: "icebath.extensions.request.duration", About: "Duration of host requests from extension code to icebath", Unit: "s",
			Kind: monitoring.Histogram, Labels: asked, From: request, Value: "duration"},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: request, About: "Extension code sent a host request to icebath",
		Severity: monitoring.Info, Labels: []monitoring.Label{{Name: "request"}, {Name: "outcome", Values: extensions.AnswerOutcomes},
			{Name: "profile", Opaque: true}, {Name: "extension", Opaque: true}}, Values: []string{"duration"}}}
}
