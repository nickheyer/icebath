package install

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/nickheyer/icebath/pkg/fsx"
)

// What the container image of icebath says of itself in its provenance marker, written when the image is built
type Provenance struct {
	Schema int `json:"schema"`
	// Image it was published as, such as ghcr.io/nickheyer/icebath
	Image string `json:"image"`
	// Version and commit of the program it was built with, the version without its v; empty when the build named none
	Version  string `json:"version"`
	Revision string `json:"revision"`
	// Program that runs its containers as the image was built for, docker unless the marker names another
	Manager string `json:"manager"`
	// The program of icebath the image carries, which the marker describes and no other; empty in a marker that names none
	Program string `json:"program"`
	// Part of icebath the program carries, as its build tags choose
	Tier Tier `json:"tier"`
}

// File the container image of icebath carries, naming the image it is; one that does not parse still marks an image
const provenance = "/etc/icebath/image-provenance.json"

// Image of icebath that is published, named in the words of an image whose marker names none
const publishedImage = "ghcr.io/nickheyer/icebath"

// Provenance marker of the container image this process runs in: whether there is one, and why the one there does not read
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

// Whether the marker describes the program at the path: the program it names, links followed, or any program for a marker that names none
func (p Provenance) Describes(exe string) bool {
	if p.Program == "" {
		return true
	}
	return exe != "" && fsx.Resolved(p.Program) == fsx.Resolved(exe)
}

// Tag of the image a pull of a newer one of the same kind names: latest for a release, main for a build of main, the channel for a build of
// another channel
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

// Whether this process runs inside a container, as Docker and Podman mark one
func Contained() bool {
	return fsx.Lexists("/.dockerenv") || fsx.Lexists("/run/.containerenv")
}

// Program that runs the containers of the image: Podman where it marked the container, else the program the marker names, else docker
func imageEngine() string {
	if fsx.Lexists("/run/.containerenv") {
		return "podman"
	}
	if p, _, err := Marker(); err == nil && p.Manager != "" {
		return p.Manager
	}
	return "docker"
}
