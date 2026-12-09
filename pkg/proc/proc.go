// Child process steps every part of icebath takes the same way: how a child is started and how its end is read
package proc

import (
	"context"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
)

// Variables of this machine a helper program needs to run: where programs, the home and temp folders and the system's own folders are,
// who the user is, the language and the time zone. None of them is a profile's or holds a credential. Each is written in upper case, as
// fold gives a name on Windows
var machine = []string{"PATH", "HOME", "USER", "LOGNAME", "LANG", "LANGUAGE", "TZ", "TMPDIR", "TMP", "TEMP", "PREFIX", "SYSTEMROOT", "WINDIR",
	"SYSTEMDRIVE", "COMSPEC", "PATHEXT", "USERPROFILE", "USERNAME", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "PROGRAMDATA",
	"PROGRAMFILES", "PROGRAMFILES(X86)", "PROGRAMW6432", "COMMONPROGRAMFILES", "NUMBER_OF_PROCESSORS", "PROCESSOR_ARCHITECTURE", "OS"}

// Whether the variable is one of this machine's that every helper program is handed: one of where programs, the home and temp folders and
// the system's own folders are, who the user is, the language and the time zone, or a language setting (LC_*). Its name is compared as the
// system compares names, in any case on Windows
func Machined(name string) bool {
	folded := fold(name)
	return slices.Contains(machine, folded) || strings.HasPrefix(folded, "LC_")
}

// Environment of a helper program that acts for no profile and may see none of the user's variables, such as one that lists processes:
// the variables of this machine and the language settings of this process, and those named besides, each as this process has it
func Machine(names ...string) map[string]string {
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[fold(name)] = true
	}
	out := map[string]string{}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			continue
		}
		if _, seen := out[name]; !seen && (wanted[fold(name)] || Machined(name)) {
			out[name] = value
		}
	}
	return out
}

// Helper program acting for no profile, such as one that lists processes: started with the variables of Machine alone and the names
// given, its console window hidden
func Helper(ctx context.Context, names []string, argv ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = Environ(Machine(names...))
	HideWindow(cmd)
	return cmd
}

// Name of a variable as the system compares it: as it is, or in upper case on Windows, where names ignore case
func fold(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}

// Environment as a child takes it, NAME=value entries sorted by name
func Environ(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for _, name := range slices.Sorted(maps.Keys(env)) {
		out = append(out, name+"="+env[name])
	}
	return out
}
