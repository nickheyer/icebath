//go:build linux

package report

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// stopped reports whether the process recorded as a lock holder is stopped by a signal or a tracer (state T or t in /proc/<pid>/stat).
// The recorded start time must match, so a reused PID or one from another PID namespace is never taken for the holder; a record without
// one stays reserved rather than being guessed at.
func stopped(holder *fsx.Record) bool {
	if holder.Ticks == nil || holder.PID <= 0 || holder.PID == os.Getpid() {
		return false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(holder.PID) + "/stat")
	if err != nil {
		return false
	}
	// The command name in field 2 can hold spaces and parentheses, so the fields are read after the last ')'.
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return false
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 || fields[0] != "T" && fields[0] != "t" {
		return false
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	return err == nil && start == *holder.Ticks
}
