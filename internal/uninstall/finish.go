package uninstall

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// What is left of an uninstall once this process ended, done then by a program the system has: files and folders removed, folders removed
// once empty, after the window that asked ended too
type finish struct {
	// Files and folders removed whole, then folders removed while they are empty, nearest first
	paths, prune []string
	// Process of the window that asked, on this computer, waited for besides this one. Zero for none
	wait int
	// File what was done is written to
	log string
}

// File of the temporary folder the program that finishes writes what it did to, named for the time the uninstall ran
func finishLog(at time.Time) string {
	return filepath.Join(os.TempDir(), "icebath-uninstall-"+at.Format("20060102-150405")+".log")
}

// Starts the program that finishes once this process ended. It waits on a pipe whose write end this process alone holds until it ends,
// however it ends, then for the window that asked, then removes what is left and writes what it did to the log
func (u *Uninstall) finish(work finish) error {
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := finisher(work)
	cmd.Env = proc.Environ(proc.Machine())
	cmd.Stdin = read
	if err := cmd.Start(); err != nil {
		read.Close()
		write.Close()
		return fmt.Errorf("the program that finishes the uninstall could not start: %w", err)
	}
	read.Close()
	cmd.Process.Release()
	u.mu.Lock()
	u.held = append(u.held, write)
	u.mu.Unlock()
	return nil
}
