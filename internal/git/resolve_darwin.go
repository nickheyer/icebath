package git

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// appleStub is the system git on macOS, a placeholder until the developer tools are installed.
const appleStub = "/usr/bin/git"

// xcodeLink is the symlink xcode-select maintains to the active developer folder.
const xcodeLink = "/var/db/xcode_select_link"

// systemGit reports whether path resolves to the system git.
func systemGit(path string) bool {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		real = path
	}
	stub, err := filepath.EvalSymlinks(appleStub)
	if err != nil {
		stub = appleStub
	}
	return real == stub
}

// stubbed reports whether executable is the system git while no developer folder holds a real git. The developer folder is
// DEVELOPER_DIR from env (the host's when env is nil, never inherited into an explicit env), else the folder xcode-select reports,
// read from its symlink so the check never starts a process and heals the moment the tools are installed.
func stubbed(executable string, env map[string]string) bool {
	if executable == "" || !systemGit(executable) {
		return false
	}
	return !developerGit(developerDir(env))
}

// developerDir returns the active developer folder.
func developerDir(env map[string]string) string {
	set := os.Getenv("DEVELOPER_DIR")
	if env != nil {
		set = env["DEVELOPER_DIR"]
	}
	if set = strings.TrimSpace(set); set != "" {
		return set
	}
	if target, err := os.Readlink(xcodeLink); err == nil {
		return target
	}
	for _, dir := range []string{"/Applications/Xcode.app/Contents/Developer", "/Library/Developer/CommandLineTools"} {
		if fsx.IsDir(dir) {
			return dir
		}
	}
	return ""
}

// developerGit reports whether dir holds an executable git. DEVELOPER_DIR may also name the Xcode app, whose tools live in
// Contents/Developer; an empty folder left behind by a macOS upgrade does not count.
func developerGit(dir string) bool {
	if dir == "" {
		return false
	}
	for _, root := range []string{dir, filepath.Join(dir, "Contents", "Developer")} {
		if fsx.Executable(filepath.Join(root, "usr", "bin", "git")) {
			return true
		}
	}
	return false
}
