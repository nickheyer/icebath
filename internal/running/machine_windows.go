//go:build windows

package running

import "golang.org/x/sys/windows/registry"

// machineID returns the Windows MachineGuid from the registry, or empty if unreadable.
func machineID() string {
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`, registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return ""
	}
	defer key.Close()
	id, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return ""
	}
	return id
}

// bootSession returns empty on Windows because process start times use wall-clock timestamps across reboots.
func bootSession() string { return "" }
