//go:build linux

package client

import (
	"os"
	"strconv"
	"strings"
	"time"
)

// clockTick is the unit of the processor times in /proc, which Linux fixes at a hundredth of a second for every architecture.
const clockTick = 10 * time.Millisecond

// processorTime returns the processor time the process pid has used, in user and kernel mode together.
func processorTime(pid int) (time.Duration, bool) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// The process name may hold spaces and parentheses, so the fields are counted from behind its closing parenthesis.
	end := strings.LastIndexByte(string(data), ')')
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(string(data)[end+1:])
	if len(fields) < 13 {
		return 0, false
	}
	user, errUser := strconv.ParseInt(fields[11], 10, 64)
	kernel, errKernel := strconv.ParseInt(fields[12], 10, 64)
	if errUser != nil || errKernel != nil {
		return 0, false
	}
	return time.Duration(user+kernel) * clockTick, true
}
