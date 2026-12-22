package icebath

import "testing"

// systemKept reads nothing on Windows, where a process has no limit on open files a server could raise, no file mode mask and no title
// a test can read.
func systemKept(*testing.T) string {
	return ""
}
