//go:build windows

package running

import "golang.org/x/sys/windows/registry"

// Name Windows gives this computer, which tells it from another of the same name; empty where it can't be read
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

// Windows names no boot: the start time of a process there is a date, which no process of a later boot shares
func bootSession() string { return "" }
