// Termux, the Linux userland of Android, as a source of programs: its apt repository read as apt reads it (the signed release, the index
// of packages, the index of contents, the archives), what the Termux of a phone holds already, the libraries Android gives apps, and the
// closure of the libraries a program needs, worked out from all of them and from the program's own ELF files
package termux

import (
	"strings"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Folder Termux installs its programs, libraries and settings into, which PREFIX names in its shells
const Prefix = "/data/data/com.termux/files/usr"

// The same folder as the members of Termux's archives and the lines of its contents index name it, without the leading slash
const Root = "data/data/com.termux/files/usr"

// Where Termux's own repository is served: the server it is published on, and the mirror termux-tools names as the default, which caches
// that server
const (
	Upstream = "https://packages.termux.dev/apt/termux-main"
	Default  = "https://packages-cf.termux.dev/apt/termux-main"
)

// Suite and component of the repository, as its release names them
const (
	Suite     = "stable"
	Component = "main"
)

// Architecture of Termux's packages for each processor as Go names it; Termux builds for these four alone
var Arches = map[string]string{"arm64": "aarch64", "arm": "arm", "amd64": "x86_64", "386": "i686"}

// Address of the signed release of a mirror of the repository
func InRelease(mirror string) string {
	return strings.TrimRight(mirror, "/") + "/dists/" + Suite + "/InRelease"
}

// Address of a file of the release, such as an index, under a mirror
func Dist(mirror, file string) string {
	return strings.TrimRight(mirror, "/") + "/dists/" + Suite + "/" + file
}

// Address of an archive under a mirror, by the Filename its index gives it
func Pool(mirror, filename string) string {
	return strings.TrimRight(mirror, "/") + "/" + strings.TrimLeft(filename, "/")
}

// Path of the index of packages of an architecture in the release, the compressed one Termux publishes
func PackagesFile(arch string) string {
	return Component + "/binary-" + arch + "/Packages.gz"
}

// Path of the index of contents of an architecture in the release
func ContentsFile(arch string) string {
	return "Contents-" + arch + ".gz"
}

// Line a person types in Termux to install its own build of the packages, in the words of the system's installers
func Install(names ...string) string {
	return proc.Installer{Manager: "pkg", Package: strings.Join(names, " ")}.Command()
}
