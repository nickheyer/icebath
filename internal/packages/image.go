package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Variable naming a folder of archives by their sha256, as the image of icebath carries the pinned archives of its programs: an install
// takes an archive from there in place of the network
const DownloadsEnv = "ICEBATH_DOWNLOADS"

// The install of this process, read once
var installation = sync.OnceValue(install.Current)

// Whether this process runs from the container image of icebath, whose programs are linked onto PATH, installed from the archives it
// carries, and whose programs laid out at build are pinned
func InImage() bool {
	return installation().Method == install.Image
}

// Archive of the sha256 in the folder of archives this process was given, empty when there is none
func carried(sha string) string {
	dir := strings.TrimSpace(os.Getenv(DownloadsEnv))
	sha = strings.ToLower(strings.TrimSpace(sha))
	if dir == "" || sha == "" || strings.ContainsAny(sha, `/\.`) {
		return ""
	}
	path := filepath.Join(dir, sha)
	if !fsx.IsFile(path) {
		return ""
	}
	return path
}

// Packages of this computer each of whose archives the folder of archives holds, which install with no network
func (h *Packages) Carried() []string {
	target := CurrentTarget()
	l := h.lock()
	var out []string
	for _, name := range h.Names() {
		p, err := h.Package(name)
		if err != nil || p.Missing(target) != "" {
			continue
		}
		artifacts := l.artifacts(name, target)
		if len(artifacts) > 0 && !slices.ContainsFunc(artifacts, func(a Artifact) bool { return carried(a.SHA256) == "" }) {
			out = append(out, name)
		}
	}
	return out
}

// Installs every package the folder of archives carries that is not installed yet, from those archives alone; why one could not be
// installed, as sentences
func (h *Packages) installCarried(ctx context.Context) []string {
	var problems []string
	for _, name := range h.Carried() {
		p, err := h.Package(name)
		if err != nil {
			continue
		}
		if got, err := h.installed(p, false); err == nil && got != nil {
			continue
		}
		if _, err := h.Ensure(ctx, h.config, name, Ensuring{Explicit: true}); err != nil && ctx.Err() == nil {
			problems = append(problems, name+" could not be installed from the archives of the image: "+err.Error())
		}
	}
	return problems
}

// Program the image of icebath laid out at build for the package and pins, as the file the package names says; false outside the image,
// for a package that names no such file, and in an image that wrote none
func (h *Packages) Pinned(name string) (string, bool) {
	p, err := h.Package(name)
	if err != nil || p.Baked == "" || !InImage() {
		return "", false
	}
	data, err := os.ReadFile(p.Baked)
	if err != nil {
		return "", false
	}
	program := strings.TrimSpace(strings.TrimPrefix(string(data), "\xef\xbb\xbf"))
	return program, program != ""
}

// The programs the image pins, by package, each with its program and the version this build pins for it
func (h *Packages) Shipped() map[string]Installed {
	if !InImage() {
		return nil
	}
	l := h.lock()
	out := map[string]Installed{}
	for _, name := range h.Names() {
		if program, ok := h.Pinned(name); ok {
			version, _ := l.version(name)
			out[name] = Installed{Path: filepath.Dir(program), Version: version, Binary: program}
		}
	}
	return out
}

// Why the package can't be changed here: the image pins it; empty when it may be
func (h *Packages) pinnedBy(name string) string {
	if _, ok := h.Pinned(name); !ok {
		return ""
	}
	return fmt.Sprintf("The image of icebath pins %s as it was built, so it is not installed, changed or removed in a running container. "+
		"Pull a newer image of icebath to change it.", name)
}

// Those of the names the image does not pin, each it pins said to the reporter; false when it pinned any
func (h *Packages) unpinned(names []string, r Reporter) ([]string, bool) {
	ok := true
	kept := slices.DeleteFunc(slices.Clone(names), func(name string) bool {
		if why := h.pinnedBy(name); why != "" {
			r.Line(why, ToneBad)
			ok = false
			return true
		}
		return false
	})
	return kept, ok
}

// Why a program the image pins can't run: it is gone from where the image laid it out, as when a volume is mounted over it; empty when
// it is there, and for a package the image does not pin
func (h *Packages) Lost(name string) string {
	program, ok := h.Pinned(name)
	if !ok || fsx.IsFile(program) {
		return ""
	}
	return fmt.Sprintf("The %s of the image of icebath is missing from %s. Pull the current image and make the container again, since a "+
		"volume mounted over the programs of the image hides them.", name, filepath.Dir(program))
}
