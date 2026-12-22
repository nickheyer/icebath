//go:build !linux && !windows

package proc

import "time"

// Hold does nothing on platforms without Linux subreaper support, where Main reserves no thread.
func Hold() (release func()) {
	return func() {}
}

// Main runs program directly on platforms without Linux subreaper support.
func Main(program func()) {
	program()
}

// Adopt is a no-op outside Linux and returns Unadopted.
func Adopt() (Reaping, error) {
	return Unadopted, nil
}

// Adopted returns Unadopted, 0 outside Linux.
func Adopted() (Reaping, int64) {
	return Unadopted, 0
}

// Sweep is a no-op outside Linux and returns 0.
func Sweep(time.Duration) int {
	return 0
}

// Unreaped returns 0 on platforms without /proc zombie inspection.
func Unreaped(int) int {
	return 0
}

// Command returns "" on platforms without /proc/<pid>/comm.
func Command(int) string {
	return ""
}
