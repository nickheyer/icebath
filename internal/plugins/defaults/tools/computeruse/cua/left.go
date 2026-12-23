package cua

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// autostartWait limits each autostart removal step, including Windows UAC elevation.
const autostartWait = 2 * time.Minute

// Autostart represents a persistent cua-driver autostart entry (systemd user unit, XDG autostart, or Windows scheduled task).
type Autostart struct {
	// Display kind and entry name.
	Kind, Name string
	// File path for a systemd unit or XDG entry, or empty on Windows.
	Path string
	// True if this entry is a systemd user unit that must be disabled before removal.
	Systemd bool
}

// Autostarts finds persistent cua-driver autostart entries with executables inside any of folders.
func Autostarts(folders []string) []Autostart {
	inside := func(program string) bool {
		for _, folder := range folders {
			if fsx.Within(fsx.Resolved(program), fsx.Resolved(folder)) {
				return true
			}
		}
		return false
	}
	home, _ := os.UserHomeDir()
	var out []Autostart
	for _, u := range units("") {
		if inside(fsx.ExpandHome(strings.ReplaceAll(u.exec, "%h", home))) {
			out = append(out, Autostart{Kind: u.kind, Name: u.unit, Path: u.path, Systemd: strings.HasSuffix(u.unit, ".service")})
		}
	}
	if windows {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		raw, err := proc.Helper(ctx, nil, "schtasks.exe", "/Query", "/TN", autostartTask, "/XML").Output()
		cancel()
		if commands, ok := taskCommands(raw); err == nil && ok {
			for _, command := range commands {
				if inside(strings.Trim(strings.TrimSpace(command), `"`)) {
					out = append(out, Autostart{Kind: "Windows logon task", Name: autostartTask})
					break
				}
			}
		}
	}
	return out
}

// Remove disables and deletes the autostart entry or Windows scheduled task.
func (a Autostart) Remove(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, autostartWait)
	defer cancel()
	if a.Path == "" {
		return deleteTask(ctx)
	}
	bus := []string{"XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"}
	systemctl, lookErr := exec.LookPath("systemctl")
	if a.Systemd && lookErr == nil {
		proc.Helper(ctx, bus, systemctl, "--user", "disable", "--now", a.Name).Run()
	}
	if err := os.Remove(a.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if a.Systemd && lookErr == nil {
		proc.Helper(ctx, bus, systemctl, "--user", "daemon-reload").Run()
	}
	return nil
}

// deleteTask removes the cua-driver Windows scheduled task, requesting elevation if needed.
func deleteTask(ctx context.Context) error {
	if proc.Helper(ctx, nil, "schtasks.exe", "/Delete", "/F", "/TN", autostartTask).Run() == nil {
		return nil
	}
	command := "$proc = Start-Process -FilePath schtasks.exe -ArgumentList @('/Delete','/F','/TN'," + psQuote(autostartTask) + ") -Verb RunAs " +
		"-Wait -PassThru -WindowStyle Hidden -ErrorAction Stop; exit $proc.ExitCode"
	if err := proc.Helper(ctx, nil, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", command).Run(); err != nil {
		return fmt.Errorf("failed to delete Windows logon task %s (may require administrator privileges): %w", autostartTask, err)
	}
	return nil
}
