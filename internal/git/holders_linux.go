package git

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// workingIn reports whether any git process works in places, reading every process's name, arguments, working folder, and
// repository variables from /proc. The second result is false when that cannot be known: an unreadable /proc, or a git whose
// working folder cannot be read, which may be working here.
func workingIn(places []string) (bool, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	self := os.Getpid()
	never := neverLocks()
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		dir := filepath.Join("/proc", entry.Name())
		comm, _ := os.ReadFile(filepath.Join(dir, "comm"))
		raw, _ := os.ReadFile(filepath.Join(dir, "cmdline"))
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if !program(string(comm)) && !(len(args) > 0 && program(args[0])) {
			continue
		}
		if len(args) == 0 || args[0] == "" {
			args = []string{strings.TrimSpace(string(comm))}
		}
		if never[subcommand(args)] {
			continue
		}
		cwd, err := os.Readlink(filepath.Join(dir, "cwd"))
		if err != nil {
			if _, gone := os.Stat(dir); gone != nil {
				continue
			}
			return false, false
		}
		env := map[string]string{}
		if data, err := os.ReadFile(filepath.Join(dir, "environ")); err == nil {
			for _, pair := range bytes.Split(data, []byte{0}) {
				if key, value, ok := strings.Cut(string(pair), "="); ok {
					env[key] = value
				}
			}
		}
		if worksIn(args, cwd, env, places) {
			return true, true
		}
	}
	return false, true
}
