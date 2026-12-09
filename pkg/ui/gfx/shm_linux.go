package gfx

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// shmDir is the folder that contains POSIX shared memory objects
const shmDir = "/dev/shm/"

// shmPut writes data to the shared memory object with the given name. The terminal unlinks the object after it reads the data.
func shmPut(name string, data []byte) error {
	return os.WriteFile(shmDir+name, data, 0o600)
}

// shmLink hard links the shared memory object from under the extra name to. The terminal unlinks the extra name, and the object
// stays reachable under the first name.
func shmLink(from, to string) error {
	return os.Link(shmDir+from, shmDir+to)
}

// shmRemove removes the shared memory object with the given name. It does nothing when the name is empty or the object is
// already gone.
func shmRemove(name string) {
	if name != "" {
		os.Remove(shmDir + name)
	}
}

// shmWorks reports whether this system can create shared memory objects. It writes and removes a probe object to find out.
func shmWorks() bool {
	name := fmt.Sprintf("icebath-%d-probe", os.Getpid())
	if err := shmPut(name, []byte{0}); err != nil {
		return false
	}
	shmRemove(name)
	return true
}

// shmSweep removes every shared memory object with a name that starts with prefix
func shmSweep(prefix string) {
	matches, _ := filepath.Glob(shmDir + prefix + "*")
	for _, m := range matches {
		os.Remove(m)
	}
}

// shmReap removes icebath shared memory objects that are older than a minute when the process that created them has exited
func shmReap() {
	entries, _ := os.ReadDir(shmDir)
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), "icebath-")
		pid, _, found := strings.Cut(rest, "-")
		if !ok || !found {
			continue
		}
		if _, err := strconv.Atoi(pid); err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil || time.Since(info.ModTime()) < time.Minute {
			continue
		}
		if _, err := os.Stat("/proc/" + pid); os.IsNotExist(err) {
			os.Remove(shmDir + e.Name())
		}
	}
}
