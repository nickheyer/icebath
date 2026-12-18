//go:build darwin

package fence

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// sandboxExec launches a command under a macOS Seatbelt profile that all descendants inherit.
const sandboxExec = "/usr/bin/sandbox-exec"

// holdsAll is false because a Seatbelt profile confines only the commands started through Start, never this process.
const holdsAll = false

// host caches whether sandbox-exec works on this machine, verified once on a scratch directory.
var host struct {
	sync.Mutex
	picked bool
	mode   Mode
	why    string
}

// pick probes sandbox-exec once on a scratch folder. Processes already inside a sandbox cannot nest another.
func pick() {
	if host.picked {
		return
	}
	host.picked = true
	if st, err := os.Stat(sandboxExec); err != nil || st.Mode()&0o111 == 0 {
		host.why = sandboxExec + " is not available to start commands under a sandbox profile."
		return
	}
	scratch, err := os.MkdirTemp("", "icebath-fence-")
	if err == nil {
		defer os.RemoveAll(scratch)
		if real, linkErr := filepath.EvalSymlinks(scratch); linkErr == nil {
			scratch = real
		}
		keep := filepath.Join(scratch, "kept")
		err = os.Mkdir(keep, 0o700)
		for _, file := range []string{filepath.Join(keep, "file"), filepath.Join(scratch, "free")} {
			if err == nil {
				err = os.WriteFile(file, nil, 0o600)
			}
		}
		if err == nil {
			err = proven(scratch, func(cmd *exec.Cmd) error { return wrapped(cmd, []string{keep}) })
		}
	}
	if err != nil {
		host.why = "Could not start commands under a sandbox profile (" + err.Error() +
			"), which happens when icebath itself is already running inside a sandbox."
		return
	}
	host.mode = Sandbox
}

// quoted formats s as a double-quoted SBPL string literal.
func quoted(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// profile builds a Seatbelt profile that allows default operations and denies writes to all kept paths.
// Existing regular files use literal matching. Directories and non-existent paths use subpath so nothing
// can be created at or beneath a kept directory path. Renameable ancestor directories deny unlink/rename
// while allowing sibling entries to be created freely.
func profile(paths []string) string {
	var b strings.Builder
	b.WriteString("(version 1)\n(allow default)\n")
	keptPath := map[string]bool{}
	for _, p := range paths {
		keptPath[p] = true
		filter := "subpath"
		if st, err := os.Lstat(p); err == nil && !st.IsDir() {
			filter = "literal"
		}
		b.WriteString("(deny file-write* (" + filter + " " + quoted(p) + "))\n")
	}
	above := map[string]bool{}
	for _, p := range paths {
		for dir := filepath.Dir(p); dir != "/" && dir != "."; dir = filepath.Dir(dir) {
			if !keptPath[dir] && !above[dir] && unix.Access(filepath.Dir(dir), unix.W_OK) == nil {
				above[dir] = true
				b.WriteString("(deny file-write-unlink (literal " + quoted(dir) + "))\n")
			}
		}
	}
	return b.String()
}

// wrapped starts cmd under sandbox-exec with the profile for paths. Commands that would fail to start
// outside the sandbox are delegated directly to cmd.Start so callers receive the normal exec error.
func wrapped(cmd *exec.Cmd, paths []string) error {
	if cmd.Err != nil || cmd.Path == "" || len(cmd.Args) == 0 || cmd.Process != nil {
		return cmd.Start()
	}
	program := cmd.Path
	if !filepath.IsAbs(program) {
		dir := cmd.Dir
		if dir == "" {
			dir, _ = os.Getwd()
		} else if !filepath.IsAbs(dir) {
			if abs, err := filepath.Abs(dir); err == nil {
				dir = abs
			}
		}
		program = filepath.Join(dir, program)
	}
	if st, err := os.Stat(program); err != nil || st.IsDir() || st.Mode()&0o111 == 0 {
		return cmd.Start()
	}
	path, args := cmd.Path, cmd.Args
	cmd.Path, cmd.Args = sandboxExec, append([]string{sandboxExec, "-p", profile(paths), "--", program}, args[1:]...)
	err := cmd.Start()
	cmd.Path, cmd.Args = path, args
	return err
}

// apply probes sandbox availability and reports false when Sandbox is active because running children
// keep their initial sandbox profile, or run outside any profile when they started while nothing is kept.
func apply(paths []string, _ bool) bool {
	host.Lock()
	defer host.Unlock()
	if len(paths) > 0 {
		pick()
	}
	return host.mode == None
}

// start runs cmd under the sandbox profile, or directly if sandboxing is unavailable.
func start(cmd *exec.Cmd, paths []string) error {
	host.Lock()
	pick()
	mode := host.mode
	host.Unlock()
	if mode != Sandbox {
		return cmd.Start()
	}
	return wrapped(cmd, paths)
}

// lift is a no-op on macOS because Seatbelt profiles restrict only started child commands.
func lift(_, _ []string) func() { return func() {} }

func renew([]string) {}

// halt has no background work to end on macOS.
func halt() {}

// state probes and returns the current macOS sandbox state.
func state() State {
	host.Lock()
	defer host.Unlock()
	pick()
	return State{Mode: host.mode, Why: host.why}
}

// elevates reports true because a setuid child keeps its inherited sandbox profile.
func elevates() bool { return true }
