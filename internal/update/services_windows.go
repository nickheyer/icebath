package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// restart restarts a Windows service via PowerShell for self-restart or SCM for other servers. A scheduled task has no restart of its
// own, so the updater restarts a server a task runs itself (restartTask, restartSelf).
func restart(ctx context.Context, sup install.Supervisor, self bool, _ func(ctx context.Context, argv []string) ([]string, string,
	error)) error {
	if sup.Kind != install.Service || sup.Name == "" {
		return errors.New("No supported Windows service manager found for this server.")
	}
	if self {
		return restartLater(sup.Name)
	}
	name, err := windows.UTF16PtrFromString(sup.Name)
	if err != nil {
		return err
	}
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return fmt.Errorf("Cannot connect to Windows Service Control Manager: %w", err)
	}
	defer windows.CloseServiceHandle(manager)
	service, err := windows.OpenService(manager, name, windows.SERVICE_STOP|windows.SERVICE_START|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return fmt.Errorf("Cannot open service %s for restart: %w", sup.Name, err)
	}
	defer windows.CloseServiceHandle(service)
	var status windows.SERVICE_STATUS
	if err := windows.ControlService(service, windows.SERVICE_CONTROL_STOP, &status); err != nil &&
		!errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return fmt.Errorf("Failed to stop service %s: %w", sup.Name, err)
	}
	deadline := time.Now().Add(restartWait)
	for {
		if err := windows.QueryServiceStatus(service, &status); err != nil {
			return err
		}
		if status.CurrentState == windows.SERVICE_STOPPED {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("Service %s did not stop within %s.", sup.Name, restartWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err := windows.StartService(service, 0, nil); err != nil {
		return fmt.Errorf("Service %s stopped but failed to restart: %w", sup.Name, err)
	}
	return nil
}

// restartLater schedules a detached PowerShell command to restart the Windows service.
func restartLater(service string) error {
	shell := filepath.Join(os.Getenv("SYSTEMROOT"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	script := "Start-Sleep -Seconds 2; Restart-Service -Name '" + strings.ReplaceAll(service, "'", "''") + "' -Force"
	cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = proc.Environ(proc.Machine())
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Failed to launch PowerShell to restart service %s: %w", service, err)
	}
	return cmd.Process.Release()
}
