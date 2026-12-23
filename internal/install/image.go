package install

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Provenance describes metadata from the container image's provenance marker written at build time.
type Provenance struct {
	Schema int `json:"schema"`
	// Published image reference, such as ghcr.io/lotekrelay/icebath.
	Image string `json:"image"`
	// Binary version (without leading v) and commit hash, or empty if unspecified.
	Version  string `json:"version"`
	Revision string `json:"revision"`
	// Default container engine for this image (docker unless overridden).
	Manager string `json:"manager"`
	// Path to the icebath binary inside the image described by this marker, or empty to match any.
	Program string `json:"program"`
}

// Path to the container image provenance marker file. Even an unparseable file indicates an image.
const provenance = "/etc/icebath/image-provenance.json"

// Default published image reference when a marker omits Image.
const publishedImage = "ghcr.io/lotekrelay/icebath"

// Marker reads the container image provenance file, returning whether it exists and any parse error.
func Marker() (Provenance, bool, error) {
	data, err := os.ReadFile(provenance)
	if errors.Is(err, fs.ErrNotExist) {
		return Provenance{}, false, nil
	}
	if err != nil {
		return Provenance{}, fsx.Lexists(provenance), err
	}
	var p Provenance
	if err := json.Unmarshal(data, &p); err != nil {
		return Provenance{}, true, err
	}
	p.Image, p.Version, p.Revision = strings.TrimSpace(p.Image), strings.TrimPrefix(strings.TrimSpace(p.Version), "v"), strings.TrimSpace(p.Revision)
	p.Manager, p.Program = strings.TrimSpace(p.Manager), strings.TrimSpace(p.Program)
	return p, true, nil
}

// Describes reports whether this provenance marker applies to the binary at exe.
func (p Provenance) Describes(exe string) bool {
	if p.Program == "" {
		return true
	}
	return exe != "" && fsx.Resolved(p.Program) == fsx.Resolved(exe)
}

// Tag returns the container image tag for updates (latest for releases, or the prerelease channel name).
func (p Provenance) Tag() string {
	_, pre, ok := strings.Cut(p.Version, "-")
	if !ok || !Valid(p.Version) {
		return "latest"
	}
	channel, _, _ := strings.Cut(pre, ".")
	if channel == "" {
		return "latest"
	}
	return channel
}

// Contained reports whether the current process is running inside a Docker or Podman container.
func Contained() bool {
	return fsx.Lexists("/.dockerenv") || fsx.Lexists("/run/.containerenv")
}

// imageEngine returns the container runtime CLI name (podman, marker.Manager, or docker).
func imageEngine() string {
	if fsx.Lexists("/run/.containerenv") {
		return "podman"
	}
	if p, _, err := Marker(); err == nil && p.Manager != "" {
		return p.Manager
	}
	return "docker"
}
