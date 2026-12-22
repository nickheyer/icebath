//go:build windows

package install

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	// Registry path for the current user's environment variables.
	environmentKey = `Environment`
	// Registry path for the current user's Apps and Features entries.
	appsKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\`
)

// Windows WM_SETTINGCHANGE broadcast parameters.
const (
	broadcast      = 0xffff
	settingChange  = 0x001a
	abortIfHung    = 0x0002
	broadcastLimit = 5000
)

var sendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")

// UserPath returns expanded entries from the user's registry PATH.
func UserPath() []string {
	key, err := registry.OpenKey(registry.CURRENT_USER, environmentKey, registry.QUERY_VALUE)
	if err != nil {
		return nil
	}
	defer key.Close()
	value, _, err := key.GetStringValue("Path")
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range strings.Split(value, ";") {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, expanded(entry))
		}
	}
	return out
}

// expanded expands Windows environment variables (such as %USERPROFILE%) in entry.
func expanded(entry string) string {
	if out, err := registry.ExpandString(entry); err == nil {
		return out
	}
	return entry
}

// samePath reports whether a and b refer to the same directory, ignoring case and trailing separators.
func samePath(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(a, `\/`), strings.TrimRight(b, `\/`))
}

// RemoveUserPath removes matching entries from the user's registry PATH while preserving its value type, returning the removed entries.
func RemoveUserPath(entries []string) ([]string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, environmentKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return nil, err
	}
	defer key.Close()
	value, kind, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var kept, removed []string
	for _, entry := range strings.Split(value, ";") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		ours := false
		for _, wanted := range entries {
			if samePath(entry, wanted) || samePath(expanded(entry), wanted) {
				ours = true
			}
		}
		if ours {
			removed = append(removed, entry)
			continue
		}
		kept = append(kept, entry)
	}
	if len(removed) == 0 {
		return nil, nil
	}
	joined := strings.Join(kept, ";")
	if kind == registry.EXPAND_SZ {
		err = key.SetExpandStringValue("Path", joined)
	} else {
		err = key.SetStringValue("Path", joined)
	}
	if err != nil {
		return nil, err
	}
	announce()
	return removed, nil
}

// AddUserPath puts dir first on the user's registry PATH unless the PATH holds it already, keeps the type of the value, tells Windows
// of the change, and reports whether the PATH changed.
func AddUserPath(dir string) (bool, error) {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, environmentKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer key.Close()
	value, kind, err := key.GetStringValue("Path")
	if errors.Is(err, registry.ErrNotExist) {
		value, kind, err = "", registry.EXPAND_SZ, nil
	}
	if err != nil {
		return false, err
	}
	entries := []string{dir}
	for _, entry := range strings.Split(value, ";") {
		if strings.TrimSpace(entry) == "" {
			continue
		}
		if samePath(entry, dir) || samePath(expanded(entry), dir) {
			return false, nil
		}
		entries = append(entries, entry)
	}
	joined := strings.Join(entries, ";")
	if kind == registry.SZ {
		err = key.SetStringValue("Path", joined)
	} else {
		err = key.SetExpandStringValue("Path", joined)
	}
	if err != nil {
		return false, err
	}
	announce()
	return true, nil
}

// UserVar returns the value of a user environment variable from the registry, or false if unset.
func UserVar(name string) (string, bool) {
	key, err := registry.OpenKey(registry.CURRENT_USER, environmentKey, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer key.Close()
	value, _, err := key.GetStringValue(name)
	return value, err == nil
}

// RemoveUserVar deletes a user environment variable from the registry and returns whether it existed.
func RemoveUserVar(name string) (bool, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, environmentKey, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return false, err
	}
	defer key.Close()
	if err := key.DeleteValue(name); err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	announce()
	return true, nil
}

// Apps reports whether the named Apps and Features registry entry exists for the current user.
func Apps(name string) bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, appsKey+name, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	key.Close()
	return true
}

// RemoveApps deletes the named Apps and Features registry entry and returns whether it existed.
func RemoveApps(name string) (bool, error) {
	err := registry.DeleteKey(registry.CURRENT_USER, appsKey+name)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// announce broadcasts WM_SETTINGCHANGE, so programs started afterwards, new shells among them, read the changed environment.
func announce() {
	name, err := windows.UTF16PtrFromString(environmentKey)
	if err != nil {
		return
	}
	var result uintptr
	sendMessageTimeout.Call(broadcast, settingChange, 0, uintptr(unsafe.Pointer(name)), abortIfHung, broadcastLimit,
		uintptr(unsafe.Pointer(&result)))
}

// keepOwner is a no-op on Windows because file replacement preserves ownership.
func keepOwner(string, os.FileInfo) {}

// documentsFolder returns the Windows Documents folder path, falling back to ~/Documents.
func documentsFolder(home string) string {
	if dir, err := windows.KnownFolderPath(windows.FOLDERID_Documents, 0); err == nil && dir != "" {
		return dir
	}
	return filepath.Join(home, "Documents")
}
