package proc

// Memory reports total and available physical memory, and swap in use, in bytes. Swap is -1 when the system does not say.
type Memory struct {
	Total, Available int64
	Swap             int64
}
