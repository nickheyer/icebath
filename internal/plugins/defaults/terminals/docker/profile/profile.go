package profile

import (
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type sockets struct{}

// Register registers mounted Docker and Podman sockets so container profiles can join their owning group.
func Register(registry *profile.Registry) {
	registry.Register(sockets{})
}

// Delete has no per-profile socket state to remove.
func (sockets) Delete(string) error {
	return nil
}

func (sockets) Joins() []profile.Socket {
	var out []profile.Socket
	for _, path := range Sockets() {
		out = append(out, profile.Socket{Path: path, Group: "docker", Title: "the Docker socket"})
	}
	return out
}

// Sockets returns candidate Docker and Podman Unix socket paths, prioritizing DOCKER_HOST and CONTAINER_HOST.
func Sockets() []string {
	var out []string
	for _, name := range []string{"DOCKER_HOST", "CONTAINER_HOST"} {
		address, err := url.Parse(strings.TrimSpace(os.Getenv(name)))
		if err == nil && address.Scheme == "unix" && address.Path != "" && !slices.Contains(out, address.Path) {
			out = append(out, address.Path)
		}
	}
	for _, path := range []string{"/var/run/docker.sock", "/run/docker.sock", "/run/podman/podman.sock"} {
		if !slices.Contains(out, path) {
			out = append(out, path)
		}
	}
	return out
}
