package uninstall

import (
	"os"
	"path/filepath"
	"time"
)

// finish is the work left for after this process exits, done by a program the operating system provides, never by icebath: paths
// removed, then empty folders removed, after the window that asked has exited too.
type finish struct {
	// paths are removed with everything in them, then prune's folders are removed while they are empty, nearest first.
	paths, prune []string
	// wait is the asking window's process id on this computer, which the cleanup waits for too. It is zero when there is no such window.
	wait int
	// log is the file the cleanup writes what it did to.
	log string
}

// finishLog returns the cleanup's log file in the temporary folder, named for the time the uninstall ran.
func finishLog(at time.Time) string {
	return filepath.Join(os.TempDir(), "icebath-uninstall-"+at.Format("20060102-150405")+".log")
}

// finish starts the cleanup that runs after this process exits. The cleanup reads a pipe, and only this process keeps the pipe's write end
// open, so the cleanup waits until this process exits, however it exits. Then it waits for the window that asked, removes what is left,
// and writes what it did to the log.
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
