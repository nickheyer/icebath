package doctor

import (
	"context"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	web *web.Web
}

// Register adds the web service and search health checks to host.
func Register(host *doctor.Doctor, w *web.Web) {
	host.Register(checks{web: w})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "web.services", Title: "Web search and pages", Area: doctor.AreaTools, Order: 40, Run: c.services},
		{Name: "web.search", Title: "Web search answers", Area: doctor.AreaTools, Order: 41, Reach: doctor.Live, Limit: time.Minute, Run: c.search},
	}
}

// services verifies that active search and page-extraction backends are available and configured.
func (c checks) services(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, capability := range []web.Capability{web.Searching, web.Reading} {
		what := "Web search"
		if capability == web.Reading {
			what = "Reading pages"
		}
		backend, err := c.web.Serving(cfg, capability)
		if err != nil {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: what + " has no service configured", Detail: doctor.Said(err),
				Fix: "Configure a service in /web.", Key: "none:" + string(capability)})
			continue
		}
		if named := c.web.Named(cfg, capability); named == backend.Name && !backend.Set(cfg) && !backend.FreeReady(cfg) {
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: what + " is set to " + backend.Title + ", which is not configured",
				Fix: "Add a key for " + backend.Title + " in /web, or choose another service.", Key: "unset:" + string(capability)})
			continue
		}
		out = append(out, doctor.Finding{Status: doctor.Good, Text: what + " uses " + backend.Title, Key: "ok:" + string(capability)})
	}
	return out, nil
}

// search runs a live test query against the active search backend.
func (c checks) search(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	backend, err := c.web.Serving(cfg, web.Searching)
	if err != nil || backend.Search == nil {
		return nil, nil
	}
	began := time.Now()
	results, err := backend.Search(ctx, cfg, "icebath", 1)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: backend.Title + " search failed", Detail: doctor.Said(err), Key: "failed",
			Fix: "Check the " + backend.Title + " key and address in /web."}}, nil
	}
	detail := "in " + strs.Span(time.Since(began).Round(10*time.Millisecond))
	if results == nil {
		detail = "with no results, " + detail
	}
	return []doctor.Finding{{Status: doctor.Good, Text: backend.Title + " search succeeded", Detail: detail}}, nil
}
