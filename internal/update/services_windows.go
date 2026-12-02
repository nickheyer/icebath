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

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Starts a server again through the service manager of Windows: another server's service stopped and started by this process; this
// process's own by Windows PowerShell, started apart from it, as the stop of the service ends this process before it could start it. Windows
// has no sudo, so what runs a program with it is not needed here
func restart(ctx context.Context, sup install.Supervisor, self bool, _ func(ctx context.Context, argv []string) ([]string, string,
	error)) error {
	if sup.Kind != install.Service || sup.Name == "" {
		return errors.New("No service manager this icebath knows runs that server, or its service has no name it could read.")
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
		return fmt.Errorf("The service manager of Windows can't be reached: %w", err)
	}
	defer windows.CloseServiceHandle(manager)
	service, err := windows.OpenService(manager, name, windows.SERVICE_STOP|windows.SERVICE_START|windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return fmt.Errorf("The service %s can't be stopped and started by this user: %w", sup.Name, err)
	}
	defer windows.CloseServiceHandle(service)
	var status windows.SERVICE_STATUS
	if err := windows.ControlService(service, windows.SERVICE_CONTROL_STOP, &status); err != nil &&
		!errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return fmt.Errorf("The service %s did not stop: %w", sup.Name, err)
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
			return fmt.Errorf("The service %s did not stop within %s.", sup.Name, restartWait)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if err := windows.StartService(service, 0, nil); err != nil {
		return fmt.Errorf("The service %s stopped and did not start again: %w", sup.Name, err)
	}
	return nil
}

// Has Windows PowerShell restart the service of this process a moment from now, in a process of its own that outlives this one
func restartLater(service string) error {
	shell := filepath.Join(os.Getenv("SYSTEMROOT"), "System32", "WindowsPowerShell", "v1.0", "powershell.exe")
	script := "Start-Sleep -Seconds 2; Restart-Service -Name '" + strings.ReplaceAll(service, "'", "''") + "' -Force"
	cmd := exec.Command(shell, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = proc.Environ(proc.Machine())
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("Windows PowerShell could not be started to restart the service %s: %w", service, err)
	}
	return cmd.Process.Release()
}
