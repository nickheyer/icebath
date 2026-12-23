// Package packages declares the Chromium package using Chrome for Testing or Playwright mirror builds.
package packages

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

//go:embed lock.json
var lock []byte

// Base CDN URL for Chrome for Testing and Playwright Chromium builds.
const cdn = "https://cdn.playwright.dev"

// testingPlatform returns the Chrome for Testing platform name of target, or "" when Chrome for Testing has no build for it.
func testingPlatform(target string) string {
	switch target {
	case "linux-x64":
		return "linux64"
	case "darwin-x64":
		return "mac-x64"
	case "darwin-arm64":
		return "mac-arm64"
	case "win32-x64", "win32-arm64":
		return "win64"
	}
	return ""
}

// mirrorPlatform returns the Playwright mirror platform name of target, or "" when the mirror has no build for it.
func mirrorPlatform(target string) string {
	if target == "linux-arm64" {
		return "linux-arm64"
	}
	return ""
}

// Marker file expected by Playwright after browser installation.
const complete = "INSTALLATION_COMPLETE"

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{chromium(packages.Pins(lock)[browser.Chromium])}})
}

// chromium returns the package definition for a pinned "revision+chromeVersion" string.
func chromium(pin packages.Pin) packages.Package {
	gaps := map[string]string{packages.Android: "Chromium is not available for Android"}
	for target := range packages.Musl() {
		gaps[target] = "Chromium is not available for musl Linux systems such as Alpine"
	}
	return packages.Package{
		Name: browser.Chromium, About: "Browser used by the agent", Feature: "Browser", Optional: true, Default: true, OffPath: true, Gaps: gaps, Pin: pin,
		// Pre-installed Chromium path inside container images.
		Baked: browser.Baked,
		// Windows on ARM runs the x64 build.
		Emulated: []string{"win32-arm64"},
		// Preserve the top-level directory from the archive for Playwright.
		Nested: true,
		Entry: func(version, _ string) string {
			revision, _, _ := strings.Cut(version, "+")
			return browser.Chromium + "-" + revision
		},
		URLs: func(version, target string) ([]string, error) {
			revision, chrome, _ := strings.Cut(version, "+")
			if platform := testingPlatform(target); platform != "" && chrome != "" {
				return []string{fmt.Sprintf("%s/builds/cft/%s/%s/chrome-%s.zip", cdn, chrome, platform, platform)}, nil
			}
			if platform := mirrorPlatform(target); platform != "" {
				return []string{fmt.Sprintf("%s/dbazure/download/playwright/builds/chromium/%s/chromium-%s.zip", cdn, revision, platform)}, nil
			}
			return nil, fmt.Errorf("No Chromium download available for %s", target)
		},
		Locate: executable,
		Stage: func(b *packages.Build) error {
			return fsx.Write(filepath.Join(b.Dir, complete), nil, 0o644)
		},
		Verify: func(entry, target string, standard func() string) string {
			if !fsx.IsFile(filepath.Join(entry, complete)) {
				return fmt.Sprintf("%s is missing from %s", complete, entry)
			}
			if executable(entry, target) == "" {
				return "the Chromium program is missing from " + entry
			}
			return standard()
		},
		// Playwright resolves browsers relative to the parent store directory.
		Env: func(entry, _ string) packages.Env {
			return packages.Env{Vars: map[string]string{"PLAYWRIGHT_BROWSERS_PATH": filepath.Dir(entry)}}
		},
	}
}

// executable returns the first matching browser binary under entry without following symlinks.
func executable(entry, target string) string {
	names := []string{"chrome", "chromium", "Google Chrome for Testing", "Chromium"}
	if strings.HasPrefix(target, "win32") {
		names = []string{"chrome.exe"}
	}
	var found string
	var walk func(dir string) bool
	walk = func(dir string) bool {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		for _, e := range entries {
			path := filepath.Join(dir, e.Name())
			if e.Type().IsRegular() && slices.Contains(names, e.Name()) {
				found = path
				return true
			}
			if e.IsDir() && walk(path) {
				return true
			}
		}
		return false
	}
	walk(entry)
	return found
}
