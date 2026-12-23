//go:build linux

package diagnostics

import (
	"context"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// systemctlTimeout bounds the systemctl query for the unit's stop timeout.
const systemctlTimeout = 2 * time.Second

// procField reads one field of /proc/<pid>/status, or "" when unreadable.
func procField(pid int, key string) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return ""
	}
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, key+":"); ok {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// summary returns the identity of pid from /proc: name, state, parent, and real user ID, never its command line.
func summary(pid int) Summary {
	s := Summary{PID: pid}
	if pid <= 0 {
		return s
	}
	s.Name, s.State = procField(pid, "Name"), procField(pid, "State")
	s.PPID, _ = strconv.Atoi(procField(pid, "PPid"))
	if fields := strings.Fields(procField(pid, "Uid")); len(fields) > 0 {
		s.UID = fields[0]
	}
	return s
}

// tracerOf returns the PID of a debugger or tracer attached to pid, or 0.
func tracerOf(pid int) int {
	n, _ := strconv.Atoi(procField(pid, "TracerPid"))
	return n
}

// loadavg returns the one-minute load average, or nil when unreadable.
func loadavg() *float64 {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return nil
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return nil
	}
	n, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return nil
	}
	return &n
}

// stopTimeout returns the TimeoutStopUSec of the systemd unit, asking the manager of the unit's scope.
func stopTimeout(unit install.Supervisor) (time.Duration, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), systemctlTimeout)
	defer cancel()
	argv := []string{"systemctl"}
	if unit.Scope == "user" {
		argv = append(argv, "--user")
	}
	argv = append(argv, "show", "--property=TimeoutStopUSec", "--value", unit.Name)
	out, err := proc.Helper(ctx, []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"}, argv...).Output()
	if err != nil {
		return 0, false
	}
	// systemctl prints the span as "1min 30s", or as microseconds on older versions.
	value := strings.TrimSpace(string(out))
	if n, err := strconv.ParseInt(value, 10, 64); err == nil && n > 0 {
		return time.Duration(n) * time.Microsecond, true
	}
	return SystemdDuration(value)
}

// Alignment compares systemd's stop timeout for this process's unit with the time a stop needs. It returns false when the process does
// not run under a systemd unit or the timeout cannot be read.
func (d *Diagnostics) Alignment() (Alignment, bool) {
	unit := install.Supervised()
	if unit.Kind != install.Systemd || unit.Name == "" {
		return Alignment{}, false
	}
	timeout, ok := stopTimeout(unit)
	if !ok {
		return Alignment{}, false
	}
	needed := d.Needed()
	return Alignment{Unit: unit.Name, Timeout: timeout, Needed: needed, Short: timeout < needed}, true
}
