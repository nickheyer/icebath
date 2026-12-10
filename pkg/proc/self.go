package proc

import "os"

// Self contains OS resource metrics for the current process, using -1 for unavailable fields.
type Self struct {
	// Current resident set size, anonymous RSS, and peak RSS in bytes.
	Resident, Anonymous, Peak int64
	// Count of currently open file descriptors or OS handles.
	Files int64
	// User and kernel CPU time consumed in seconds.
	User, System float64
}

// CPU returns total user and system CPU time in seconds, or -1 if either is unavailable.
func (s Self) CPU() float64 {
	if s.User < 0 || s.System < 0 {
		return -1
	}
	return s.User + s.System
}

// unknown returns a Self with all fields initialized to -1.
func unknown() Self {
	return Self{Resident: -1, Anonymous: -1, Peak: -1, Files: -1, User: -1, System: -1}
}

// openIn counts entries in a /proc/self/fd or /dev/fd directory, excluding the directory's own descriptor.
func openIn(dir string) int64 {
	folder, err := os.Open(dir)
	if err != nil {
		return -1
	}
	defer folder.Close()
	names, err := folder.Readdirnames(-1)
	if err != nil {
		return -1
	}
	return int64(max(len(names)-1, 0))
}
