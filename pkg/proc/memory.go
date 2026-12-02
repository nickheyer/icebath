package proc

// Memory of this computer as the system tells it, in bytes: in all, and free for new work
type Memory struct {
	Total, Available int64
}
