package proc

// What this process does with the processes orphaned below it
type Reaping int

const (
	// Nothing: they go to the first process of the system or of the container, as for any program
	Unadopted Reaping = iota
	// This process is the first of its container, and every process orphaned in the container is handed to it
	First
	// This process made itself the reaper of its descendants, and those orphaned below it are handed to it
	Adopting
)
