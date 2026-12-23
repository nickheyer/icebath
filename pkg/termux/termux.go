// Package termux parses Termux apt metadata, device package state, and ELF dependencies to compute package closures.
package termux

import (
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Prefix is Termux's installation prefix directory ($PREFIX).
const Prefix = "/data/data/com.termux/files/usr"

// Root is Prefix without the leading slash, matching archive member and Contents paths.
const Root = "data/data/com.termux/files/usr"

// Upstream and Default repository URLs for Termux main packages.
const (
	Upstream = "https://packages.termux.dev/apt/termux-main"
	Default  = "https://packages-cf.termux.dev/apt/termux-main"
)

// Suite and Component names for the Termux apt repository.
const (
	Suite     = "stable"
	Component = "main"
)

// Arches maps Go GOARCH values to Termux architecture names, built on first use.
var Arches = sync.OnceValue(func() map[string]string {
	return map[string]string{"arm64": "aarch64", "arm": "arm", "amd64": "x86_64", "386": "i686"}
})

// InRelease returns the signed InRelease URL for mirror.
func InRelease(mirror string) string {
	return strings.TrimRight(mirror, "/") + "/dists/" + Suite + "/InRelease"
}

// Dist returns the URL for file under the repository suite on mirror.
func Dist(mirror, file string) string {
	return strings.TrimRight(mirror, "/") + "/dists/" + Suite + "/" + file
}

// Pool returns the archive URL for filename under mirror.
func Pool(mirror, filename string) string {
	return strings.TrimRight(mirror, "/") + "/" + strings.TrimLeft(filename, "/")
}

// PackagesFile returns the compressed Packages index path for arch.
func PackagesFile(arch string) string {
	return Component + "/binary-" + arch + "/Packages.gz"
}

// ContentsFile returns the compressed Contents index path for arch.
func ContentsFile(arch string) string {
	return "Contents-" + arch + ".gz"
}

// Install returns the Termux pkg command to install names.
func Install(names ...string) string {
	return proc.Installer{Manager: "pkg", Package: strings.Join(names, " ")}.Command()
}
