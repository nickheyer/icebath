package proc

import "os"

// Self lists the figures the system reports about this process. Each field is -1 where the system does not report it
type Self struct {
	// Memory resident now, the anonymous part of it that no file backs, and the most memory ever resident, in bytes
	Resident, Anonymous, Peak int64
	// Files, sockets, pipes and other descriptors or handles open now
	Files int64
	// Seconds of processor time spent running the process's own code and spent by the system working for it
	User, System float64
}

// CPU returns the seconds of processor time the process used in user and system mode together, or -1 when the system does not report
// either one
func (s Self) CPU() float64 {
	if s.User < 0 || s.System < 0 {
		return -1
	}
	return s.User + s.System
}

// unknown returns a Self with every field unknown
func unknown() Self {
	return Self{Resident: -1, Anonymous: -1, Peak: -1, Files: -1, User: -1, System: -1}
}

// openIn counts the descriptors this process has open from a folder with one name for each, or returns -1 when the folder can't be read.
// The listing opens a descriptor for the folder, and the count leaves that descriptor out. It reads only the names, because stat fails on
// some descriptors, kqueues among them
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
