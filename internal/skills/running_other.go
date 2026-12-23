//go:build !linux

package skills

import (
	"os"
	"sync"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// pinned is the executable's identity stamp, read once from the path this process started from.
var pinned = sync.OnceValue(func() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	return fsx.Identity(path)
})

// Pin reads the executable's identity stamp while the process starts. These systems reach the file only by its path, and another
// process can replace the file there at any moment, as an update run elsewhere does while windows and commands keep running the old
// build, so the program entry reads the stamp before anything else the process does.
func Pin() {
	pinned()
}

// running returns the identity stamp Pin read, reading it at this first need when nothing called Pin.
func running() string {
	return pinned()
}
