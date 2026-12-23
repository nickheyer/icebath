//go:build !linux && !windows

package client

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// processorWait bounds the one ps run a reading takes.
const processorWait = 2 * time.Second

// processorTime returns the processor time the process pid has used, as ps reports it: days, hours, minutes and seconds.
func processorTime(pid int) (time.Duration, bool) {
	if pid <= 0 {
		return 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), processorWait)
	defer cancel()
	out, err := proc.Helper(ctx, nil, "/bin/ps", "-o", "time=", "-p", strconv.Itoa(pid)).Output()
	text := strings.TrimSpace(string(out))
	if err != nil || text == "" {
		return 0, false
	}
	days := 0
	if before, after, ok := strings.Cut(text, "-"); ok {
		if days, err = strconv.Atoi(before); err != nil {
			return 0, false
		}
		text = after
	}
	total := time.Duration(days) * 24 * time.Hour
	parts := strings.Split(text, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	for i, part := range parts {
		value, err := strconv.ParseFloat(part, 64)
		if err != nil {
			return 0, false
		}
		unit := time.Second
		switch len(parts) - i {
		case 3:
			unit = time.Hour
		case 2:
			unit = time.Minute
		}
		total += time.Duration(value * float64(unit))
	}
	return total, true
}
