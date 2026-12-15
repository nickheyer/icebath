//go:build unix

package term

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

func killPID(pid int) error {
	return syscall.Kill(pid, syscall.SIGKILL)
}

// Processes returns a map of live PID to parent PID (excluding zombies) from /proc or ps, or an empty map on failure.
func Processes() map[int]int {
	if table := readProcTable("/proc"); len(table) > 0 {
		return table
	}
	return readPSTable()
}

// readProcTable reads Linux-style /proc/<pid>/stat files from procDir.
// Returns an empty map on systems where /proc lacks Linux stat files (Solaris, illumos, AIX, FreeBSD).
func readProcTable(procDir string) map[int]int {
	table := map[int]int{}
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return table
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join(procDir, entry.Name(), "stat"))
		if err != nil {
			continue
		}
		// Command name is wrapped in parentheses and may contain spaces, so parse fields after the last ')'.
		stat := string(data)
		end := strings.LastIndexByte(stat, ')')
		if end < 0 {
			continue
		}
		fields := strings.Fields(stat[end+1:])
		if len(fields) < 2 || fields[0] == "Z" {
			continue
		}
		if ppid, err := strconv.Atoi(fields[1]); err == nil {
			table[pid] = ppid
		}
	}
	return table
}

// readPSTable queries ps for PID-to-PPID mappings using portable SysV/POSIX flags on Solaris, illumos, and AIX,
// or BSD flags with zombie filtering elsewhere (falling back to portable POSIX flags if needed).
func readPSTable() map[int]int {
	switch runtime.GOOS {
	case "solaris", "illumos", "aix":
		out, err := proc.Helper(context.Background(), nil, "ps", "-eo", "pid=,ppid=").Output()
		if err != nil {
			return map[int]int{}
		}
		return parsePSTable(string(out))
	}
	out, err := proc.Helper(context.Background(), nil, "ps", "-axo", "pid=,ppid=,stat=").Output()
	if err != nil {
		out, err = proc.Helper(context.Background(), nil, "ps", "-eo", "pid=,ppid=").Output()
		if err != nil {
			return map[int]int{}
		}
	}
	return parsePSTable(string(out))
}

// parsePSTable parses whitespace-separated "pid ppid [stat]" lines from ps output, excluding zombies when stat is present.
func parsePSTable(out string) map[int]int {
	table := map[int]int{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || len(fields) >= 3 && strings.HasPrefix(fields[2], "Z") {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		ppid, err2 := strconv.Atoi(fields[1])
		if err1 == nil && err2 == nil {
			table[pid] = ppid
		}
	}
	return table
}
