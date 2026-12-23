package botdesktop

import (
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Maximum HTTP disk cache size in bytes for the persistent browser profile.
const diskCache = 256 << 20

// System Chrome/Chromium binaries checked in priority order.
var systemBrowsers = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}

// SharedArgs returns the browser arguments shared between agent launches and the dock icon.
func SharedArgs() []string {
	return []string{"--test-type", "--ozone-platform=x11", "--start-maximized", "--disk-cache-size=" + strconv.Itoa(diskCache)}
}

// ProfileDir returns the desktop browser profile directory.
func ProfileDir(cfg *config.Config) string {
	if pinned := browser.ProfileDir(cfg); pinned != "" {
		return pinned
	}
	return filepath.Join(StateDir(cfg), "browser-profile")
}

func windowed(exe string) bool { return fsx.Executable(exe) && !browser.Headless(exe) }

// Executable returns the Chromium binary for the desktop (pinned, managed, or system), or empty if none is found.
func (d *Desktop) Executable(cfg *config.Config) string {
	if pinned := browser.Pinned(cfg); pinned != "" && windowed(pinned) {
		return pinned
	}
	managed := func() string {
		if exe := d.browser.Executable(cfg, false); exe != "" && windowed(exe) {
			return exe
		}
		return ""
	}
	finders := []func() string{managed, systemBrowser}
	if !root() && browser.AppArmor() {
		slices.Reverse(finders)
	}
	for _, find := range finders {
		if exe := find(); exe != "" {
			return exe
		}
	}
	return ""
}

func systemBrowser() string {
	for _, name := range systemBrowsers {
		if found, err := exec.LookPath(name); err == nil {
			return found
		}
	}
	return ""
}

// dock returns the Chromium binary and profile directory for the dock Browser icon.
func (d *Desktop) dock(cfg *config.Config) (string, string, bool) {
	exe := d.Executable(cfg)
	if exe == "" {
		return "", "", false
	}
	return exe, ProfileDir(cfg), true
}

// dockArgv builds the launch command for the dock Browser icon.
func dockArgv(exe, profile string, bypass bool) []string {
	argv := append([]string{exe, "--user-data-dir=" + profile, "--remote-debugging-port=0"}, browser.QuietArgs()...)
	argv = append(argv, SharedArgs()...)
	if bypass {
		argv = append(argv, browser.BypassArgs...)
	}
	return argv
}

// execLine formats the Exec line for the dock desktop entry with Desktop Entry escaping.
func execLine(exe, profile string, bypass bool) string {
	var parts []string
	for _, arg := range dockArgv(exe, profile, bypass) {
		var b strings.Builder
		for _, ch := range arg {
			if strings.ContainsRune("\"`$\\", ch) {
				b.WriteByte('\\')
			}
			b.WriteRune(ch)
		}
		parts = append(parts, `"`+strings.ReplaceAll(b.String(), `\`, `\\`)+`"`)
	}
	return "Exec=" + strings.Join(parts, " ")
}
