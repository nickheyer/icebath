package board

import (
	"fmt"
	"os"

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Id of a new task: t_ and eight lower case hex digits
func NewID() string {
	return "t_" + strs.Random(4)
}

// Key every request made for a task sticks by at a router that keeps a conversation on one backend: those of its write-up and its split,
// of the turns of its worker and of the calls of its judge
func Affinity(task string) string {
	return Source + ":" + task
}

// Claim of an attempt run by this icebath: the host and the process
func Owner() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "unknown"
	}
	return fmt.Sprintf("%s:%d", host, os.Getpid())
}
