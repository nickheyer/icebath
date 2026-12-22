//go:build !linux

package logx

import "os"

// collapse removes the whole blocks within the first limit bytes of a file where the system can do that in one step. This system
// cannot: it returns 0 and changes nothing, and a rotation in place empties the log instead.
func collapse(*os.File, int64) int64 {
	return 0
}
