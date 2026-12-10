//go:build windows

package install

import "golang.org/x/sys/windows/registry"

// wingetEntry looks up a WinGet package's Uninstall registry entry under HKCU or 64-bit HKLM, returning its path, version,
// machine-wide flag, and whether it was found.
func wingetEntry(name string) (string, string, bool, bool) {
	for _, hive := range []struct {
		root    registry.Key
		name    string
		access  uint32
		machine bool
	}{
		{registry.CURRENT_USER, `HKEY_CURRENT_USER`, registry.QUERY_VALUE, false},
		{registry.LOCAL_MACHINE, `HKEY_LOCAL_MACHINE`, registry.QUERY_VALUE | registry.WOW64_64KEY, true},
	} {
		key, err := registry.OpenKey(hive.root, appsKey+name, hive.access)
		if err != nil {
			continue
		}
		version, _, _ := key.GetStringValue("DisplayVersion")
		key.Close()
		return hive.name + `\` + appsKey + name, version, hive.machine, true
	}
	return "", "", false, false
}
