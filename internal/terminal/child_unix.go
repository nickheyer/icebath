//go:build !windows

package terminal

import (
	"os"
	"os/exec"
)

// attachPipe passes the reply read pipe as fd 3 and the request write pipe as fd 4.
func attachPipe(cmd *exec.Cmd, replies, requests *os.File) (ChildPipe, error) {
	cmd.ExtraFiles = []*os.File{replies, requests}
	return ChildPipe{Replies: 3, Requests: 4}, nil
}
