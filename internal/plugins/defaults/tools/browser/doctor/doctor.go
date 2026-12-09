package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	tools    *tools.Browser
	browser  *browser.Browser
	packages *packages.Packages
}

func Register(registry *doctor.Registry, b *tools.Browser, host *browser.Browser, pk *packages.Packages) {
	registry.Register(checks{tools: b, browser: host, packages: pk})
}

// The checks of where pages open, for a profile whose browser tools are on
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	if slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), tools.Exec) {
		return nil
	}
	return []doctor.Check{
		{Name: "browser.place", Title: "Browser", Area: doctor.AreaTools, Order: 30, Run: c.place},
		{Name: "browser.start", Title: "Browser starts", Area: doctor.AreaTools, Order: 31, Reach: doctor.Live, Limit: 90 * time.Second,
			Run: c.start},
	}
}

// Whether pages can open where the profile has them open: a service no plugin brings, one that lacks its keys, a browser attached to, or the
// Chromium of this computer, which is installed on repair where icebath builds one
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	cloud, err := c.browser.Cloud(cfg)
	if unknown, ok := errors.AsType[*browser.UnknownError](err); ok {
		return []doctor.Finding{{Status: doctor.Fail, Text: "The browser setting is " + unknown.Name + ", and no installed plugin provides it",
			Key: "unknown", Fix: "Pick a browser in /browser, or install the " + unknown.Name + " plugin.",
			Repair: func(context.Context) (string, error) {
				return "Pages open in this computer's Chromium", cfg.Set(browserconfig.CloudProvider, browserconfig.Local)
			}}}, nil
	}
	if err != nil {
		return nil, err
	}
	if cloud != nil {
		if cloud.Available != nil && !cloud.Available(cfg) {
			var keys []string
			for _, key := range cloud.Keys {
				keys = append(keys, key.Env)
			}
			return []doctor.Finding{{Status: doctor.Fail, Text: cloud.Title + " lacks its keys, so pages can't open", Detail: strings.Join(keys, ", "),
				Fix: "Give " + cloud.Title + " its keys in /browser, or pick another browser there.", Key: "keys"}}, nil
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Pages open in " + cloud.Title}}, nil
	}
	// The address with each credential query parameter, long path token and user info password masked, where a cloud browser may carry
	// its key
	if shown := c.tools.Shown(cfg); shown != "" {
		return []doctor.Finding{{Status: doctor.Good, Text: "Pages open in the browser attached at " + tools.Masked(cfg, shown)}}, nil
	}
	if found := c.browser.Resolved(cfg); found != "" {
		return []doctor.Finding{{Status: doctor.Good, Text: "Pages open in this computer's Chromium", Detail: found}}, nil
	}
	finding := doctor.Finding{Status: doctor.Warn, Text: "Chromium is not installed, so the browser tools can't open pages",
		Fix: strs.Full(c.browser.MissingHint(cfg)), Key: "chromium"}
	pinned := c.browser.Executable(cfg, true) != c.browser.Executable(cfg, false)
	if !pinned && !c.browser.Unbuilt() && !browser.Docker() && !proc.Android() {
		finding.Repair = func(ctx context.Context) (string, error) {
			if _, err := c.packages.Ensure(ctx, cfg, browser.Chromium, packages.Ensuring{Explicit: true}); err != nil {
				return "", err
			}
			return "Installed Chromium", nil
		}
	}
	return []doctor.Finding{finding}, nil
}

// Whether a Chromium of this computer starts and answers, started in a throwaway profile and stopped again
func (c checks) start(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cloud, err := c.browser.Cloud(cfg); err != nil || cloud != nil || c.tools.Shown(cfg) != "" || c.browser.Resolved(cfg) == "" {
		return nil, nil
	}
	took, err := c.tools.Trial(ctx, cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Chromium does not start", Detail: strs.Opening(err.Error()), Key: "dead",
			Fix: strs.Full(err.Error())}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Chromium starts and answers", Detail: "in " + strs.Span(took.Round(100*time.Millisecond))}}, nil
}
