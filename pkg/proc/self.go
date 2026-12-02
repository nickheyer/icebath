package proc

// What the system says of this process, in bytes and seconds; -1 for what it does not say here
type Self struct {
	// Memory resident now, the part of it no file backs, and the most that was ever resident
	Resident, Anonymous, Peak int64
	// Files, sockets and other handles open
	Files int64
	// Seconds of processor time it took, its own and the system's for it
	User, System float64
}

// Processor time of the process in all, its own and the system's for it; -1 where the system does not say
func (s Self) CPU() float64 {
	if s.User < 0 || s.System < 0 {
		return -1
	}
	return s.User + s.System
}

// What nothing was read of yet
func unknown() Self {
	return Self{Resident: -1, Anonymous: -1, Peak: -1, Files: -1, User: -1, System: -1}
}
