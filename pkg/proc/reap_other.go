//go:build !linux && !windows

package proc

import "time"

// Runs the program: only Linux hands the processes orphaned below a process to it, so nothing is kept apart for them here
func Main(program func()) {
	program()
}

// Takes up no orphans, which only Linux hands to a process that asks
func Adopt() (Reaping, error) {
	return Unadopted, nil
}

// How this process takes up the processes orphaned below it, and how many it reaped: none here
func Adopted() (Reaping, int64) {
	return Unadopted, 0
}

// Ends nothing, as this process takes up no orphans
func Sweep(time.Duration) int {
	return 0
}

// How many processes whose parent is the one with the pid ended and wait for it to reap them: none this system tells of
func Unreaped(int) int {
	return 0
}

// Name of the program the process with the pid runs, which this system does not tell through a file: empty
func Command(int) string {
	return ""
}
