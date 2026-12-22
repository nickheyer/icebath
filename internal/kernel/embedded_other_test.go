//go:build !unix

package kernel

import "testing"

// systemKept reads nothing on Windows, where a process has no limit on open files a server raises and no title a test can read.
func systemKept(*testing.T) string {
	return ""
}
