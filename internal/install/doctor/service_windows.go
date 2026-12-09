//go:build windows

package doctor

import (
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

// Whether the service manager starts the Windows service with this name again after every failure: the service has at least one recovery
// action and each one is a restart, because the manager takes one action per failure in turn and repeats the last one. The manager is
// opened only to connect and the service only to read its configuration, rights that an account without administrator rights holds,
// where mgr.Connect asks for every right
func restartsOnFailure(name string) (bool, error) {
	pointer, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return false, err
	}
	manager, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, err
	}
	defer windows.CloseServiceHandle(manager)
	handle, err := windows.OpenService(manager, pointer, windows.SERVICE_QUERY_CONFIG)
	if err != nil {
		return false, err
	}
	defer windows.CloseServiceHandle(handle)
	actions, err := (&mgr.Service{Name: name, Handle: handle}).RecoveryActions()
	if err != nil {
		return false, err
	}
	if len(actions) == 0 {
		return false, nil
	}
	for _, action := range actions {
		if action.Type != mgr.ServiceRestart {
			return false, nil
		}
	}
	return true, nil
}
