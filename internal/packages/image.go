package packages

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// DownloadsEnv specifies a directory of pre-fetched archives keyed by SHA-256 used instead of network downloads.
const DownloadsEnv = "ICEBATH_DOWNLOADS"

// Cached installation metadata for the current process.
var installation = sync.OnceValue(install.Current)

// InImage reports whether this process is running inside an icebath container image.
func InImage() bool {
	return installation().Method == install.Image
}

// carried returns the path to a pre-fetched archive matching sha in DownloadsEnv, or "" if absent.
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

// Carried returns package names with all pinned archives for the current target present locally.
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

// installCarried installs missing packages from local Carried archives and returns any error messages.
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
			problems = append(problems, name+" could not be installed from image archives: "+err.Error())
		}
	}
	return problems
}

// Pinned returns the baked-in binary path for name when running inside an image, or false otherwise.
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

// Shipped returns the map of baked-in image programs and their pinned versions.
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

// pinnedBy returns an error message if name is baked into the container image, or "" if mutable.
func (h *Packages) pinnedBy(name string) string {
	if _, ok := h.Pinned(name); !ok {
		return ""
	}
	return fmt.Sprintf("%s is built into the icebath image and cannot be installed, changed, or removed in a running container. "+
		"Pull a newer icebath image to update it.", name)
}

// unpinned filters out image-pinned packages, reporting an error for each skipped package.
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

// Lost returns a diagnostic message if an image-pinned binary is missing from disk.
func (h *Packages) Lost(name string) string {
	program, ok := h.Pinned(name)
	if !ok || fsx.IsFile(program) {
		return ""
	}
	return fmt.Sprintf("Image-pinned %s is missing from %s. Pull the current image and recreate the container, and check for a "+
		"volume mounted over image programs.", name, filepath.Dir(program))
}
