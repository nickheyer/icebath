package cua

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Longest a step of removing a way the driver starts on its own may take, the administrator's approval of the logon task's included
const autostartWait = 2 * time.Minute

// One way the driver starts on its own that outlives icebath: a systemd user unit, an XDG autostart entry, or the Windows logon task
type Autostart struct {
	// What it is and its name, as a person reads them
	Kind, Name string
	// File of a unit or entry, empty for the logon task
	Path string
	// A systemd user unit, stopped and disabled before its file goes
	Systemd bool
}

// Every way the driver starts on its own whose program lies in one of the folders, such as those of icebath's package manager: the units
// and entries of the user's config folder, and the Windows logon task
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

// Stops and removes the way the driver starts on its own: a systemd user unit is stopped and disabled, its file removed and systemd told;
// an entry's file is removed; the logon task is deleted, with an administrator's approval when Windows asks for one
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

// Deletes the logon task of the driver, asking Windows for an administrator's approval when this user may not
func deleteTask(ctx context.Context) error {
	if proc.Helper(ctx, nil, "schtasks.exe", "/Delete", "/F", "/TN", autostartTask).Run() == nil {
		return nil
	}
	command := "$proc = Start-Process -FilePath schtasks.exe -ArgumentList @('/Delete','/F','/TN'," + psQuote(autostartTask) + ") -Verb RunAs " +
		"-Wait -PassThru -WindowStyle Hidden -ErrorAction Stop; exit $proc.ExitCode"
	if err := proc.Helper(ctx, nil, "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-Command", command).Run(); err != nil {
		return fmt.Errorf("Windows did not delete the logon task %s, which an administrator's approval removes: %w", autostartTask, err)
	}
	return nil
}
