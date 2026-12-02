package profile

import (
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/profile"
)

type sockets struct{}

// The sockets of the Docker and Podman daemons mounted into the container, whose group the account of the container image joins as the
// container starts, so the Docker sandbox reaches the daemon once icebath works as that account
func Register(registry *profile.Registry) {
	registry.Register(sockets{})
}

// The sockets keep nothing of a profile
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

// Sockets of the Docker and Podman daemons a computer or a container may have, the ones DOCKER_HOST and CONTAINER_HOST name first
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
