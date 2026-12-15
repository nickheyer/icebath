//go:build !linux

package logx

import "os"

// collapse cuts whole blocks off the start of a log where the system can do that in one step. This one cannot: it returns 0 and
// changes nothing.
func collapse(*os.File, int64) int64 {
	return 0
}
