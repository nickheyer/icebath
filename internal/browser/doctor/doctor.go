package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	browserconfig "github.com/lotekrelay/icebath/v2/internal/browser/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
)

type checks struct {
	browser *browser.Browser
}

// Register registers the check verifying the image-pinned Chromium binary.
func Register(host *doctor.Doctor, br *browser.Browser) {
	host.Register(checks{browser: br})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "browser.image", Title: "Image Chromium", Area: doctor.AreaTools, Order: 35, Run: c.image}}
}

// image verifies that the browser uses the Chromium binary pinned by the container image.
func (c checks) image(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	shipped, pinned := c.browser.Shipped()
	if !pinned || shipped == "" {
		return nil, nil
	}
	runs := c.browser.Resolved(cfg)
	if runs == shipped {
		return []doctor.Finding{{Status: doctor.Good, Text: "Browser uses the image-pinned Chromium", Detail: shipped}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "Browser does not match the image-pinned Chromium", Detail: runs,
		Fix: "Clear " + browserconfig.ExecutablePath + " to use the image's Chromium.", Key: "other",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(browserconfig.ExecutablePath, ""); err != nil {
				return "", err
			}
			return "Cleared " + browserconfig.ExecutablePath + " to use the image's Chromium.", nil
		}}}, nil
}
