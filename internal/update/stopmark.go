package update

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/launch"
)

// Stop is how the service manager that runs this server took part in a stop that a termination signal began.
type Stop int

const (
	// StopUnknown is a stop no service manager that can tell runs this server through.
	StopUnknown Stop = iota
	// StopOrdered is a stop the service manager ordered, such as systemctl stop or a system shutdown.
	StopOrdered
	// StopRestart is a stop the service manager ordered to start the server again, such as systemctl restart.
	StopRestart
	// StopStray is a termination signal the service manager did not send while it keeps the server running, such as a kill by hand, under
	// a unit whose restart policy starts the server again after it ends with the restart status.
	StopStray
)

// Stopped tells, for a stop a termination signal began, whether the systemd unit that runs this server is stopping or restarting it.
// It asks systemd itself, so no marker has to be written before the signal: while systemd stops a unit it is deactivating and holds
// the stop or restart job. A unit still active received a signal systemd did not send, which counts as stray only when the unit's
// restart policy starts the server again after the restart status; under any other unit the signal stops the server as asked. A
// question systemd does not answer before ctx ends counts as StopUnknown, so the stop goes ahead as asked.
func Stopped(ctx context.Context) Stop {
	sup := install.Supervised()
	if sup.Kind != install.Systemd || sup.Name == "" {
		return StopUnknown
	}
	systemctl := []string{"systemctl"}
	if sup.Scope == "user" {
		systemctl = append(systemctl, "--user")
	}
	jobs, err := systemOutput(ctx, append(systemctl, "list-jobs", "--no-legend", "--no-pager", "--full", sup.Name)...)
	if err == nil {
		for line := range strings.Lines(jobs) {
			// Each line holds the job ID, the unit, the job type and its state.
			fields := strings.Fields(line)
			if len(fields) < 3 || fields[1] != sup.Name {
				continue
			}
			switch fields[2] {
			case "restart", "try-restart", "reload-or-restart", "reload-or-try-restart":
				return StopRestart
			case "stop":
				return StopOrdered
			}
		}
	}
	shown, err := systemOutput(ctx, append(systemctl, "show", "--property=ActiveState", "--property=Restart",
		"--property=RestartForceExitStatus", sup.Name)...)
	if err != nil {
		return StopUnknown
	}
	state, restarts := "", false
	for line := range strings.Lines(shown) {
		name, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch name {
		case "ActiveState":
			state = value
		case "Restart":
			restarts = restarts || value == "on-failure" || value == "always"
		case "RestartForceExitStatus":
			restarts = restarts || slices.Contains(strings.Fields(value), strconv.Itoa(launch.RestartExit))
		}
	}
	switch {
	case state == "deactivating":
		return StopOrdered
	case (state == "active" || state == "reloading") && restarts:
		return StopStray
	}
	return StopUnknown
}
