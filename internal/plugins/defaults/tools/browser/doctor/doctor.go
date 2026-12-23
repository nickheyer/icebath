package doctor

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	tools    *tools.Browser
	browser  *browser.Browser
	packages *packages.Packages
}

func Register(registry *doctor.Registry, b *tools.Browser, host *browser.Browser, pk *packages.Packages) {
	registry.Register(checks{tools: b, browser: host, packages: pk})
}

// Checks returns browser readiness checks when browser_exec is enabled.
func (c checks) Checks(cfg *config.Config) []doctor.Check {
	if slices.Contains(cfg.GetStringSlice(toolsconfig.Disabled), tools.Exec) {
		return nil
	}
	return []doctor.Check{
		{Name: "browser.place", Title: "Browser", Area: doctor.AreaTools, Order: 30, Run: c.place},
		{Name: "browser.start", Title: "Browser starts", Area: doctor.AreaTools, Order: 31, Reach: doctor.Live, Limit: 90 * time.Second,
			Run: c.start},
		{Name: "browser.engine", Title: "Lightpanda", Area: doctor.AreaTools, Order: 32, Run: c.engine},
	}
}

// place verifies the configured local, attached, or cloud browser provider and offers repairs when applicable.
func (c checks) place(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	cloud, err := c.browser.Cloud(cfg)
	if unknown, ok := errors.AsType[*browser.UnknownError](err); ok {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Browser provider " + unknown.Name + " is not provided by any installed plugin",
			Key: "unknown", Fix: "Choose another place for the browser in " + browserconfig.CloudProvider + " (/browser services lists them), " +
				"or install the " + unknown.Name + " plugin.",
			Repair: func(context.Context) (string, error) {
				return "Configured browser to use local Chromium", cfg.Set(browserconfig.CloudProvider, browserconfig.Local)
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
			return []doctor.Finding{{Status: doctor.Fail, Text: cloud.Title + " is missing required credentials", Detail: strings.Join(keys, ", "),
				Fix: "Set the credentials " + cloud.Title + " needs (/browser " + cloud.Name + " names its settings), or choose another place " +
					"for the browser in " + browserconfig.CloudProvider + ".", Key: "keys"}}, nil
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Using " + cloud.Title}}, nil
	}
	// Mask credential query parameters, path tokens, and userinfo passwords in the URL.
	if shown := c.tools.Shown(cfg); shown != "" {
		return []doctor.Finding{{Status: doctor.Good, Text: "Using attached browser at " + tools.Masked(cfg, shown)}}, nil
	}
	// Lightpanda is its own engine, so local sessions need no Chromium while it runs.
	engine := c.tools.Lightpanda(cfg)
	lightpanda := engine.Selected && engine.Shadow == ""
	if found := c.browser.Resolved(cfg); found != "" {
		if lightpanda {
			return []doctor.Finding{{Status: doctor.Good, Text: "Chromium is installed, and Engine is Lightpanda", Detail: found}}, nil
		}
		return []doctor.Finding{{Status: doctor.Good, Text: "Using local Chromium", Detail: found}}, nil
	}
	if lightpanda {
		return []doctor.Finding{{Status: doctor.Note, Text: "Chromium is not installed, which Lightpanda does not need",
			Detail: "Engine is Lightpanda"}}, nil
	}
	finding := doctor.Finding{Status: doctor.Warn, Text: "Chromium is not installed, so browser tools cannot open pages",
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

// engine reports whether the selected Lightpanda engine runs: another browser setting may take precedence, or its binary may be missing.
func (c checks) engine(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	engine := c.tools.Lightpanda(cfg)
	switch {
	case !engine.Selected:
		return nil, nil
	case engine.Shadow != "":
		return []doctor.Finding{{Status: doctor.Warn, Text: "Lightpanda is selected, but " + engine.Shadow + " takes precedence",
			Fix: engine.Unshadow, Key: "shadowed"}}, nil
	case engine.Binary == "":
		return []doctor.Finding{{Status: doctor.Warn, Text: "Lightpanda is selected but not installed",
			Detail: "browser tools fail until it is installed", Fix: strs.Full(tools.LightpandaMissing()), Key: "missing"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Lightpanda", Detail: engine.Binary + ", started for each browser session"}}, nil
}

// start verifies that local Chromium launches and responds using a temporary profile.
func (c checks) start(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if cloud, err := c.browser.Cloud(cfg); err != nil || cloud != nil || c.tools.Shown(cfg) != "" || c.browser.Resolved(cfg) == "" {
		return nil, nil
	}
	took, err := c.tools.Trial(ctx, cfg)
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Chromium failed to start", Detail: strs.Opening(err.Error()), Key: "dead",
			Fix: strs.Full(err.Error())}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Chromium launches and responds", Detail: "in " + strs.Span(took.Round(100*time.Millisecond))}}, nil
}
