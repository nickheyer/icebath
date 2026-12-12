package apps

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// applicationDirs are where macOS keeps application bundles, which Windows does not have.
func applicationDirs() []string { return nil }

// flatpakDirs are where flatpak links launchers, which Windows does not have.
func flatpakDirs() []string { return nil }

// snapDirs are where snap links commands, which Windows does not have.
func snapDirs() []string { return nil }

// commandDirs are where tools install outside PATH: per-user programs, Scoop and WinGet links, then per-user tool folders.
func commandDirs() []string {
	return []string{"%LOCALAPPDATA%/Programs", "%USERPROFILE%/scoop/shims", "%LOCALAPPDATA%/Microsoft/WinGet/Links", "%USERPROFILE%/.local/bin",
		"%USERPROFILE%/.cargo/bin", "%APPDATA%/npm", "%USERPROFILE%/.bun/bin", "%LOCALAPPDATA%/Volta/bin"}
}

// uninstallRoots are the registry keys holding uninstall entries: machine-wide, machine-wide for 32-bit programs, then per user.
var uninstallRoots = []struct {
	hive registry.Key
	path string
}{
	{registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
	{registry.LOCAL_MACHINE, `SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall`},
	{registry.CURRENT_USER, `SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall`},
}

// uninstallEntries returns each uninstall entry whose display name starts with prefix, machine-wide before per user. An entry that
// vanishes while it is read, or a value it leaves out, reads as empty.
func uninstallEntries(prefix string) []uninstall {
	var out []uninstall
	for _, root := range uninstallRoots {
		key, err := registry.OpenKey(root.hive, root.path, registry.ENUMERATE_SUB_KEYS|registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		names, _ := key.ReadSubKeyNames(-1)
		for _, name := range names {
			entry, err := registry.OpenKey(key, name, registry.QUERY_VALUE)
			if err != nil {
				continue
			}
			display, _, _ := entry.GetStringValue("DisplayName")
			if display != "" && strings.HasPrefix(display, prefix) {
				version, _, _ := entry.GetStringValue("DisplayVersion")
				location, _, _ := entry.GetStringValue("InstallLocation")
				out = append(out, uninstall{name: display, version: version, location: strings.Trim(strings.TrimSpace(location), `"`)})
			}
			entry.Close()
		}
		key.Close()
	}
	return out
}

// peVersion returns the file version an executable's version resource names, as four dot-separated numbers.
func peVersion(path string) (string, error) {
	size, err := windows.GetFileVersionInfoSize(path, nil)
	if err != nil || size == 0 {
		return "", errNoVersion
	}
	block := make([]byte, size)
	if err := windows.GetFileVersionInfo(path, 0, size, unsafe.Pointer(&block[0])); err != nil {
		return "", err
	}
	var fixed *windows.VS_FIXEDFILEINFO
	var length uint32
	if err := windows.VerQueryValue(unsafe.Pointer(&block[0]), `\`, unsafe.Pointer(&fixed), &length); err != nil || fixed == nil || length == 0 {
		return "", errNoVersion
	}
	ms, ls := fixed.FileVersionMS, fixed.FileVersionLS
	version := fmt.Sprintf("%d.%d.%d.%d", ms>>16, ms&0xffff, ls>>16, ls&0xffff)
	// fixed points into block, which stays alive until the version is read.
	runtime.KeepAlive(block)
	return version, nil
}

// percentVar matches a %NAME% reference.
var percentVar = regexp.MustCompile(`%([^%\\/:]+)%`)

// expandPercent expands the %NAME% references Windows paths use, leaving a name that is not set as written.
func expandPercent(path string) string {
	return percentVar.ReplaceAllStringFunc(path, func(found string) string {
		if value, ok := os.LookupEnv(found[1 : len(found)-1]); ok {
			return value
		}
		return found
	})
}
