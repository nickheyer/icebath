package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/browser"
	browserconfig "github.com/nickheyer/icebath/v2/internal/browser/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
)

type checks struct {
	browser *browser.Browser
}

// Registers the check that the browser runs the Chromium the image of icebath pins
func Register(host *doctor.Doctor, br *browser.Browser) {
	host.Register(checks{browser: br})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "browser.image", Title: "Image Chromium", Area: doctor.AreaTools, Order: 35, Run: c.image}}
}

// In the image, whether the browser of the profile runs the Chromium the image pins, the one it was built with: one the settings name in
// its place is a choice the repair takes back. Nothing to say outside the image. A Chromium missing from the image is said under Programs
func (c checks) image(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	shipped, pinned := c.browser.Shipped()
	if !pinned || shipped == "" {
		return nil, nil
	}
	runs := c.browser.Resolved(cfg)
	if runs == shipped {
		return []doctor.Finding{{Status: doctor.Good, Text: "The browser runs the Chromium the image pins", Detail: shipped}}, nil
	}
	return []doctor.Finding{{Status: doctor.Warn, Text: "The browser is not the Chromium pinned by the image", Detail: runs,
		Fix: "Clear Program in /browser to use the image's Chromium.", Key: "other",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(browserconfig.ExecutablePath, ""); err != nil {
				return "", err
			}
			return "Cleared Program in /browser, so the browser uses the image's Chromium.", nil
		}}}, nil
}
