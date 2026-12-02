package monitoring

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

// Happening of each request an extension made that a feature of icebath answers, as it ended
const request = "icebath.extensions.request"

type measures struct {
	config     *config.Config
	extensions *extensions.Extensions
}

// What the extensions measure of themselves: those each profile installed, those whose code runs now, those with an update waiting, and
// each request their code made of icebath, which the host tells as it ends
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

// A measure of each profile, its value read from the extensions of its settings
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
		{Name: "icebath.extensions.installed", About: "Extensions each profile installed", Unit: "{extension}", Kind: monitoring.Gauge,
			Labels: profiled, Read: m.each(func(cfg *config.Config) int { return len(m.extensions.Installed(cfg)) })},
		{Name: "icebath.extensions.running", About: "Extensions whose code runs now in this icebath", Unit: "{extension}", Kind: monitoring.Gauge,
			Labels: profiled, Read: m.each(func(cfg *config.Config) int { return len(m.extensions.Running(cfg.Profile())) })},
		{Name: "icebath.extensions.updates", About: "Extensions with a newer version waiting", Unit: "{extension}", Kind: monitoring.Gauge,
			Labels: profiled, Read: m.each(func(cfg *config.Config) int { return len(m.extensions.Updates(cfg)) })},
		{Name: "icebath.extensions.requests", About: "Requests the code of extensions made of icebath, by request and how each ended",
			Unit: "{request}", Kind: monitoring.Counter, Labels: asked, From: request},
		{Name: "icebath.extensions.request.duration", About: "How long the requests the code of extensions made of icebath took", Unit: "s",
			Kind: monitoring.Histogram, Labels: asked, From: request, Value: "duration"},
	}
}

func (measures) Happenings() []monitoring.Happening {
	return []monitoring.Happening{{Name: request, About: "The code of an extension asked icebath for something a feature answers",
		Severity: monitoring.Info, Labels: []monitoring.Label{{Name: "request"}, {Name: "outcome", Values: extensions.AnswerOutcomes},
			{Name: "profile", Opaque: true}, {Name: "extension", Opaque: true}}, Values: []string{"duration"}}}
}
