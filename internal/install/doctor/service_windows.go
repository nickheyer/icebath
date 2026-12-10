//go:build windows

package doctor

import (
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc/mgr"
)

// restartsOnFailure checks whether every configured recovery action on the Windows service restarts it,
// opening only with query rights so non-administrators can run it.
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
