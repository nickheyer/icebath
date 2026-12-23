package doctor

import (
	"context"
	"errors"
	"io/fs"
	"net"
	"os"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/profile"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Timeout when probing a mounted Docker socket.
const dialWait = 2 * time.Second

type checks struct{}

// Register adds Docker daemon socket checks for containerized runs.
func Register(registry *doctor.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "docker.socket", Title: "Docker socket in container", Area: doctor.AreaTools, Order: 40, Run: socket}}
}

// socket checks whether mounted Docker or Podman sockets are accessible to the current user inside a container.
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
			out = append(out, doctor.Finding{Status: doctor.Good, Text: "icebath can connect to the mounted daemon socket",
				Detail: path, Key: "reached:" + path})
			continue
		}
		finding := doctor.Finding{Status: doctor.Warn, Text: "Mounted daemon socket is not accessible", Detail: path +
			", " + doctor.Said(err), Key: "unusable:" + path, Fix: "Run the container as root (default) so the image user joins the " +
			"socket owner group, or grant the current user access to the socket group on the host."}
		if !errors.Is(err, os.ErrPermission) {
			finding.Fix = "Start the daemon on the host or remount its socket; the mounted socket is not accepting connections."
		}
		if used {
			finding.Status = doctor.Fail
		}
		out = append(out, finding)
	}
	return out, nil
}
