package uninstall

import (
	"os"
	"time"
)

// finish describes post-exit cleanup run by an OS helper after icebath and the process of the client that asked for the uninstall exit.
type finish struct {
	// paths are deleted recursively; prune directories are removed while empty, nearest first.
	paths, prune []string
	// wait is the PID of the process of the client that asked for the uninstall on this computer, or 0 if none.
	wait int
	// log is the path where the cleanup helper writes its output.
	log string
}

// finishLog exclusively pre-creates a 0600 temporary cleanup log file for the uninstall timestamp, returning "" on failure.
func finishLog(at time.Time) string {
	f, err := os.CreateTemp("", "icebath-uninstall-"+at.Format("20060102-150405")+"-*.log")
	if err != nil {
		return ""
	}
	name := f.Name()
	_ = f.Close()
	return name
}

// finish launches the post-exit cleanup helper. It keeps the pipe write end open until this process exits, then the helper waits for the
// process of the client that asked for the uninstall, removes remaining paths, and logs the results.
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
