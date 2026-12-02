// The native library of Microsoft's sign-in broker, msalruntime, which the Entra ID sign-ins of Azure Foundry load to sign in through the
// broker of Windows, WSL and macOS and through the account of VS Code
package packages

import (
	_ "embed"

	"github.com/nickheyer/icebath/v2/internal/packages"
)

// Name of the library's package
const MSALRuntime = "msalruntime"

//go:embed lock.json
var lock []byte

func Register(registry *packages.Registry) {
	registry.Register(packages.Declared{Tools: []packages.Package{msalRuntime(packages.Pins(lock)[MSALRuntime])}})
}

// Microsoft publishes the library inside the wheels of pymsalruntime, which are zip archives. The Linux build is the one for the GNU C
// library 2.24 and newer, the oldest Microsoft makes, so the most systems load it. A library is loaded rather than run, so it has no smoke
// run and goes on no PATH
func msalRuntime(pin packages.Pin) packages.Package {
	gaps := map[string]string{packages.Android: "Microsoft makes no msalruntime library for Android",
		"linux-arm64": "Microsoft makes no msalruntime library for Linux on ARM"}
	for target := range packages.Musl {
		gaps[target] = "Microsoft makes no msalruntime library for Linux systems built on musl, such as Alpine"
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
