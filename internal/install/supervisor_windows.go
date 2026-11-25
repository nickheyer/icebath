package install

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// The Windows service that runs this process, found by its process id among the services of this computer; a service whose name can't
// be read is one with no name
func supervisor() Supervisor {
	if is, err := svc.IsWindowsService(); err != nil || !is {
		return Supervisor{}
	}
	found := Supervisor{Kind: Service}
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_ENUMERATE_SERVICE)
	if err != nil {
		return found
	}
	defer windows.CloseServiceHandle(manager)
	var needed, count, resume uint32
	// The first call learns how much room the list needs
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
