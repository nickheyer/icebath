package board

import (
	"fmt"
	"os"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// NewID generates a random task ID prefixed with t_.
func NewID() string {
	return "t_" + strs.Random(4)
}

// Affinity returns the routing affinity key for all requests associated with task.
func Affinity(task string) string {
	return Source + ":" + task
}

// Owner returns the host:pid claim identifier for the current process.
func Owner() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return fmt.Sprintf("%s:%d", host, os.Getpid())
}
