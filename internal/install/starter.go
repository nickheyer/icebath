package install

import (
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// embeds is worked out once: a program whose main module is not icebath's is another program that runs an icebath server in its own
// process.
var embeds = sync.OnceValue(func() bool {
	info, ok := debug.ReadBuildInfo()
	return ok && info.Main.Path != "" && info.Main.Path != mainModule
})

// Embeds reports whether the running program is another program that runs an icebath server in its own process, so its executable is
// not the icebath program. The icebath program and the tests of icebath's own packages are not.
func Embeds() bool {
	return embeds()
}

// starter returns the icebath program, with its links resolved, that a profile launcher or a service definition starts: the running
// program when it is icebath, else the first icebath program found on PATH or in the install folders of this account and of the
// computer.
func starter() (string, error) {
	if !Embeds() {
		if exe := program(); exe != "" {
			return exe, nil
		}
		return "", errors.New("The path of the running icebath program is unknown.")
	}
	name := ProgramName(runtime.GOOS)
	var candidates []string
	if found, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(found); err == nil {
			candidates = append(candidates, abs)
		}
	}
	for _, system := range []bool{false, true} {
		if tree := Tree(system); tree != "" {
			candidates = append(candidates, filepath.Join(tree, name))
		}
		if bin := Bin(system); bin != "" {
			candidates = append(candidates, filepath.Join(bin, name))
		}
	}
	for _, candidate := range candidates {
		if _, err := Read(candidate); err == nil {
			return fsx.Resolved(candidate), nil
		}
	}
	return "", errors.New("This icebath server runs inside another program, and no icebath program was found on this computer to start " +
		"in its place. Install icebath, then try again.")
}

// Starter returns the path a profile launcher starts the icebath program at: the program starter finds, through the link on PATH that
// leads to it when there is one, so a package manager that moves the program to a new folder on an upgrade keeps the launcher working.
func Starter() (string, error) {
	exe, err := starter()
	if err != nil {
		return "", err
	}
	return launchPath(exe), nil
}
