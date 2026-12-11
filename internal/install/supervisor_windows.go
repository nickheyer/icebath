package install

import (
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// supervisor detects the Windows service hosting this process by matching PID against active services, else the scheduled task
// whose launcher named itself in TaskVariable.
func supervisor() Supervisor {
	if is, err := svc.IsWindowsService(); err != nil || !is {
		if name := strings.TrimSpace(os.Getenv(TaskVariable)); name != "" {
			found := Supervisor{Kind: Task, Name: name}
			if os.Getenv(LaunchVariable) == launchStartup {
				found.Scope = StartupScope
			}
			return found
		}
		return Supervisor{}
	}
	found := Supervisor{Kind: Service}
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_ENUMERATE_SERVICE)
	if err != nil {
		return found
	}
	defer windows.CloseServiceHandle(manager)
	var needed, count, resume uint32
	// First call queries the required buffer size.
	windows.EnumServicesStatusEx(manager, windows.SC_ENUM_PROCESS_INFO, windows.SERVICE_WIN32, windows.SERVICE_ACTIVE, nil, 0, &needed,
		&count, &resume, nil)
	if needed == 0 {
		return found
	}
	buf := make([]byte, needed)
	resume = 0
	if windows.EnumServicesStatusEx(manager, windows.SC_ENUM_PROCESS_INFO, windows.SERVICE_WIN32, windows.SERVICE_ACTIVE, &buf[0], needed,
		&needed, &count, &resume, nil) != nil {
		return found
	}
	services := unsafe.Slice((*windows.ENUM_SERVICE_STATUS_PROCESS)(unsafe.Pointer(&buf[0])), count)
	for _, service := range services {
		if service.ServiceStatusProcess.ProcessId == uint32(os.Getpid()) {
			found.Name = windows.UTF16PtrToString(service.ServiceName)
			break
		}
	}
	return found
}
