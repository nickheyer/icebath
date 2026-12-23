// Package packages registers the default cua-driver package.
package packages

import (
	_ "embed"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	computeruseconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// CuaDriver is the package name for cua-driver.
const CuaDriver = "cua-driver"

// UpdateCheck is the environment variable that turns cua-driver self-update checks on or off.
const UpdateCheck = "CUA_DRIVER_RS_UPDATE_CHECK"

// TelemetryOff returns the environment variables that disable cua-driver telemetry, in a map the caller owns.
func TelemetryOff() map[string]string {
	return map[string]string{"CUA_DRIVER_RS_TELEMETRY_ENABLED": "false", "CUA_TELEMETRY_ENABLED": "false", "CUA_TELEMETRY": "0", "DO_NOT_TRACK": "1"}
}

//go:embed lock.json
var lock []byte

// Register declares the cua-driver package and its post-install setup hook.
func Register(registry *packages.Registry, settle packages.Settle) {
	registry.Register(packages.Declared{Tools: []packages.Package{cuaDriver(packages.Pins(lock)[CuaDriver])}})
	registry.Register(packages.Settles{CuaDriver: settle})
}

// cuaDriver defines the package metadata for upstream trycua/cua releases.
func cuaDriver(pin packages.Pin) packages.Package {
	gaps := map[string]string{packages.Android: "cua-driver does not provide an Android build"}
	for target := range packages.Musl() {
		gaps[target] = "cua-driver does not provide builds for musl-based Linux (such as Alpine)"
	}
	return packages.Package{
		Name: CuaDriver, About: "Lets the agent use the apps on your screen", Feature: "Computer use", Section: computeruseconfig.Key, Optional: true, Default: true, Gaps: gaps, Pin: pin,
		Binary: map[string]string{
			"darwin-arm64": "CuaDriver.app/Contents/MacOS/cua-driver",
			"darwin-x64":   "CuaDriver.app/Contents/MacOS/cua-driver",
			"win32":        "cua-driver.exe",
			"posix":        "cua-driver",
		},
		URLs: func(version, target string) ([]string, error) {
			arch, ok := map[string]string{"darwin-x64": "darwin-universal", "darwin-arm64": "darwin-universal", "linux-x64": "linux-x86_64",
				"linux-arm64": "linux-arm64", "win32-x64": "windows-x86_64", "win32-arm64": "windows-arm64"}[target]
			if !ok {
				return nil, fmt.Errorf("no cua-driver download available for %s", target)
			}
			ext, variant := "tar.gz", "-binary"
			if strings.HasPrefix(target, "win32") {
				ext = "zip"
			}
			if strings.HasPrefix(target, "darwin") {
				variant = ""
			}
			return []string{fmt.Sprintf("https://github.com/trycua/cua/releases/download/cua-driver-rs-v%s/cua-driver-rs-%s-%s%s.%s", version, version, arch,
				variant, ext)}, nil
		},
		Latest: func(cfg *config.Config, target, locked string) ([]string, error) {
			return packages.GitHubTags(cfg, "trycua/cua", "cua-driver-rs-v")
		},
		// Hoist the release directory contents and remove the bundled SDK.
		Stage: func(b *packages.Build) error {
			if err := packages.Flatten(b.Dir); err != nil {
				return err
			}
			return os.RemoveAll(filepath.Join(b.Dir, "sdk"))
		},
		// Run smoke probes with the base machine environment and telemetry disabled.
		ProbeEnv: func() map[string]string {
			env := proc.Machine()
			maps.Copy(env, TelemetryOff())
			env[UpdateCheck] = "false"
			return env
		},
	}
}
