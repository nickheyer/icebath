package uninstall

import (
	"os"
	"path/filepath"
	"time"
)

// finish describes post-exit cleanup run by an OS helper after icebath and the requesting window exit.
type finish struct {
	// paths are deleted recursively; prune directories are removed while empty, nearest first.
	paths, prune []string
	// wait is the requesting window PID on this machine, or 0 if none.
	wait int
	// log is the path where the cleanup helper writes its output.
	log string
}

// finishLog returns the temporary cleanup log path for the uninstall timestamp.
func finishLog(at time.Time) string {
	return filepath.Join(os.TempDir(), "icebath-uninstall-"+at.Format("20060102-150405")+".log")
}

// finish launches the post-exit cleanup helper. It keeps the pipe write end open until this process exits, then the helper waits for the
// requesting window, removes remaining paths, and logs the results.
func (u *Uninstall) finish(work finish) error {
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	err = launch(work, read)
	read.Close()
	if err != nil {
		write.Close()
		return err
	}
	u.mu.Lock()
	u.held = append(u.held, write)
	u.mu.Unlock()
	return nil
}
