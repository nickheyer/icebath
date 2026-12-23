//go:build !linux && !windows

package worktrees

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// scan passes each running process's cwd from lsof to see until see returns true.
func scan(see func(pid int, place string) bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out, err := proc.Helper(ctx, nil, "lsof", "-n", "-P", "-w", "-d", "cwd", "-F", "pn").Output()
	if len(out) == 0 && err != nil {
		return
	}
	pid, found := 0, false
	for line := range strings.Lines(string(out)) {
		line = strings.TrimRight(line, "\r\n")
		switch {
		case strings.HasPrefix(line, "p"):
			pid, _ = strconv.Atoi(line[1:])
			found = false
		case strings.HasPrefix(line, "n") && pid > 0 && !found:
			found = see(pid, line[1:])
		}
	}
}
