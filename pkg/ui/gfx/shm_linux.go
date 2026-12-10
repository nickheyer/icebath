package gfx

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// shmDir is the directory for POSIX shared memory segments.
const shmDir = "/dev/shm/"

// shmPut writes data to /dev/shm/name.
func shmPut(name string, data []byte) error {
	return os.WriteFile(shmDir+name, data, 0o600)
}

// shmLink hard-links from to under /dev/shm so the terminal can unlink to while from remains.
func shmLink(from, to string) error {
	return os.Link(shmDir+from, shmDir+to)
}

// shmRemove removes /dev/shm/name if non-empty.
func shmRemove(name string) {
	if name != "" {
		os.Remove(shmDir + name)
	}
}

// shmWorks probes whether POSIX shared memory files can be created and removed.
func shmWorks() bool {
	name := fmt.Sprintf("icebath-%d-probe", os.Getpid())
	if err := shmPut(name, []byte{0}); err != nil {
		return false
	}
	shmRemove(name)
	return true
}

// shmSweep removes all /dev/shm files matching prefix.
func shmSweep(prefix string) {
	matches, _ := filepath.Glob(shmDir + prefix + "*")
	for _, m := range matches {
		os.Remove(m)
	}
}

// shmReap deletes stale icebath shared memory segments older than 1 minute whose creator PID has exited.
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
