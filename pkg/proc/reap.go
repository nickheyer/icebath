package proc

// Reaping describes how the current process handles orphaned descendant processes.
type Reaping int

const (
	// Orphans are reparented to system/container PID 1.
	Unadopted Reaping = iota
	// This process is container PID 1 and collects all orphaned processes.
	First
	// This process enabled PR_SET_CHILD_SUBREAPER to collect orphaned descendants.
	Adopting
)
