// Package packages declares the msalruntime native library package used by Azure Foundry broker sign-ins.
package packages

import (
	_ "embed"

	"github.com/lotekrelay/icebath/v2/internal/packages"
)

// MSALRuntime is the package name for the msalruntime native library.
const MSALRuntime = "msalruntime"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{msalRuntime(packages.Pins(lock)[MSALRuntime])}})
}

// msalRuntime configures the msalruntime package from pymsalruntime wheels (glibc 2.24+ on Linux) and skips PATH and smoke probes because it is a loaded library.
func msalRuntime(pin packages.Pin) packages.Package {
	gaps := map[string]string{packages.Android: "Microsoft does not publish msalruntime for Android",
		"linux-arm64": "Microsoft does not publish msalruntime for Linux on ARM"}
	for target := range packages.Musl() {
		gaps[target] = "Microsoft does not publish msalruntime for musl-based Linux systems such as Alpine"
	}
	return packages.Package{
		Name: MSALRuntime, About: "Signs in to Microsoft Entra ID through the sign-in broker", Feature: "Providers", Optional: true, OffPath: true,
		NoProbe: true, Nested: true, Gaps: gaps, Pin: pin,
		Binary: map[string]string{
			"darwin-arm64": "pymsalruntime/libmsalruntime_arm64.dylib",
			"darwin-x64":   "pymsalruntime/libmsalruntime_x86_64.dylib",
			"linux-x64":    "pymsalruntime/libmsalruntime.so",
			"win32-arm64":  "pymsalruntime/msalruntime_arm64.dll",
			"win32-x64":    "pymsalruntime/msalruntime.dll",
		},
	}
}
