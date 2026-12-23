package skills

import "github.com/lotekrelay/icebath/v2/pkg/fsx"

// Pin reads nothing on Linux, where running finds the file this process runs at any moment after the start.
func Pin() {}

// running returns the executable's identity stamp, or empty when it cannot be read. It reads the file through the process's own link to
// it, so a binary replaced at the same path after this process started is never taken for the one running. It never falls back to the
// path this process started from, since by the time a sync first asks, that path may lead to a replacing binary.
func running() string {
	return fsx.Identity("/proc/self/exe")
}
