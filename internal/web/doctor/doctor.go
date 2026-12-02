package doctor

import (
	"context"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	web *web.Web
}

// Registers the checks of the services that answer web searches and read pages
func Register(host *doctor.Doctor, w *web.Web) {
	host.Register(checks{web: w})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "web.services", Title: "Web search and pages", Area: doctor.AreaTools, Order: 40, Run: c.services},
		{Name: "web.search", Title: "Web search answers", Area: doctor.AreaTools, Order: 41, Reach: doctor.Live, Limit: time.Minute, Run: c.search},
	}
}

// Whether a service answers searches and one reads pages, as a call of the tools finds them, and that a service the settings pick is set up
func (c checks) services(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, capability := range []web.Capability{web.Searching, web.Reading} {
		what := "Web search"
		if capability == web.Reading {
			what = "Reading pages"
		}
		backend, err := c.web.Serving(cfg, capability)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: what + " has no service that can answer", Detail: doctor.Said(err),
				Fix: "Set up a service in /web.", Key: "none:" + string(capability)})
			continue
		}
		if named := c.web.Named(cfg, capability); named == backend.Name && !backend.Set(cfg) && !backend.FreeReady(cfg) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: what + " picks " + backend.Title + ", which is not set up",
				Fix: "Give " + backend.Title + " its key in /web, or pick another service there.", Key: "unset:" + string(capability)})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Good, Text: what + " goes to " + backend.Title, Key: "ok:" + string(capability)})
	}
	return out, nil
}

// One search of the service that answers searches, as the tool would make it
func (c checks) search(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.web.Serving(cfg, web.Searching)
	if err != nil || backend.Search == nil {
		return nil, nil
	}
	began := time.Now()
	results, err := backend.Search(ctx, cfg, "icebath", 1)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: backend.Title + " does not answer a search", Detail: doctor.Said(err), Key: "failed",
			Fix: "Check the key and the address of " + backend.Title + " in /web."}}, nil
	}
	detail := "in " + strs.Span(time.Since(began).Round(10*time.Millisecond))
	if results == nil {
		detail = "with no results, " + detail
	}
	return []doctor.Finding{{Status: doctor.Good, Text: backend.Title + " answers a search", Detail: detail}}, nil
}
