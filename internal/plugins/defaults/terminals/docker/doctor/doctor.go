package doctor

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/profile"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Longest a look at whether a socket of the daemon takes a connection waits
const dialWait = 2 * time.Second

type checks struct{}

// Whether the user icebath works as in its container can use the Docker socket mounted into it
func Register(registry *doctor.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "docker.socket", Title: "Docker socket in the container", Area: doctor.AreaTools, Order: 40, Run: socket}}
}

// Whether each socket of a Docker or Podman daemon mounted into the container takes a connection of the user icebath works as: one it may
// not use stops the Docker sandbox, a failure when the profile runs its commands there; nothing outside a container
func socket(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	if !proc.Contained() {
		return nil, nil
	}
	used := strings.EqualFold(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)), "docker")
	var out []doctor.Finding
	for _, path := range profile.Sockets() {
		info, err := os.Stat(path)
		if err != nil || info.Mode()&fs.ModeSocket == 0 {
			continue
		}
		conn, err := httpx.Dialing(&net.Dialer{Timeout: dialWait})(ctx, "unix", path)
		if err == nil {
			conn.Close()
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "icebath reaches the daemon through the socket mounted into its container",
				Detail: path, Key: "reached:" + path})
			continue
		}
		finding := doctor.Finding{Status: doctor.Warn, Text: "The socket of the daemon mounted into the container can't be used", Detail: path +
			", " + doctor.Said(err), Key: "unusable:" + path, Fix: "Start the container as root, the default, so the account of the image joins " +
			"the group that owns the socket, or give the socket a group the account is in on the computer."}
		if !errors.Is(err, os.ErrPermission) {
			finding.Fix = "Start the daemon on the computer, or mount its socket again: the one in the container answers no connection."
		}
		if used {
			finding.Status = doctor.Fail
		}
		out = append(out, finding)
	}
	return out, nil
}
