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
	// Key of the current user's environment variables
	environmentKey = `Environment`
	// Key the Apps and Features entries of the current user sit under
	appsKey = `Software\Microsoft\Windows\CurrentVersion\Uninstall\`
)

// Message of a broadcast that the settings of the user changed, the window it goes to and how long one window may hold it up
const (
	broadcast      = 0xffff
	settingChange  = 0x001a
	abortIfHung    = 0x0002
	broadcastLimit = 5000
)

var sendMessageTimeout = windows.NewLazySystemDLL("user32.dll").NewProc("SendMessageTimeoutW")

// Entries of the user PATH in the registry, each with the variables it names expanded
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

// Entry with the variables it names, such as %USERPROFILE%, expanded
func expanded(entry string) string {
	if out, err := registry.ExpandString(entry); err == nil {
		return out
	}
	return entry
}

// Whether two PATH entries name one folder, case and a trailing separator aside
func samePath(a, b string) bool {
	return strings.EqualFold(strings.TrimRight(a, `\/`), strings.TrimRight(b, `\/`))
}

// Removes the entries from the user PATH, each matched as written or with its variables expanded, keeping the kind of the value: the entries
// it removed as they were written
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

// Puts the folder first on the user PATH of the registry, as the install script does, keeping the kind of the value (an expanding one when
// there is none yet), and tells the session: whether it added it, false when the PATH named it already as written or expanded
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

// Value of the user variable in the registry, false when it has none
func UserVar(name string) (string, bool) {
	key, err := registry.OpenKey(registry.CURRENT_USER, environmentKey, registry.QUERY_VALUE)
	if err != nil {
		return "", false
	}
	defer key.Close()
	value, _, err := key.GetStringValue(name)
	return value, err == nil
}

// Removes the user variable from the registry: whether it was there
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

// Whether the current user has the Apps and Features entry of the key
func Apps(name string) bool {
	key, err := registry.OpenKey(registry.CURRENT_USER, appsKey+name, registry.QUERY_VALUE)
	if err != nil {
		return false
	}
	key.Close()
	return true
}

// Removes the Apps and Features entry of the key: whether it was there
func RemoveApps(name string) (bool, error) {
	err := registry.DeleteKey(registry.CURRENT_USER, appsKey+name)
	if errors.Is(err, registry.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Tells the programs of the session that the user's environment changed, as the settings of Windows do, so a terminal opened next reads it
func announce() {
	name, err := windows.UTF16PtrFromString(environmentKey)
	if err != nil {
		return
	}
	var result uintptr
	sendMessageTimeout.Call(broadcast, settingChange, 0, uintptr(unsafe.Pointer(name)), abortIfHung, broadcastLimit,
		uintptr(unsafe.Pointer(&result)))
}

// Windows keeps a file's owner through a replace, so there is nothing to put back
func keepOwner(string, os.FileInfo) {}

// Documents folder of the user wherever it was moved, such as into OneDrive; the one in the home when Windows names none
func documentsFolder(home string) string {
	if dir, err := windows.KnownFolderPath(windows.FOLDERID_Documents, 0); err == nil && dir != "" {
		return dir
	}
	return filepath.Join(home, "Documents")
}
