//go:build !windows && !linux && !darwin && !freebsd && !dragonfly && !netbsd && !openbsd

package proc

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// startDrift allows 2 seconds of drift in centiseconds because ps lstart has one-second resolution.
const startDrift = 200

// psWait bounds external ps invocations so wedged mounts or uninterruptible sleep cannot block process checks indefinitely.
const psWait = 3 * time.Second

// psOutput runs ps with args under psWait and abandons a stuck ps goroutine when the timeout fires.
func psOutput(args []string, extraEnv ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), psWait)
	cmd := Helper(ctx, nil, "ps", args...)
	if len(extraEnv) > 0 {
		cmd.Env = append(cmd.Env, extraEnv...)
	}
	type result struct {
		out []byte
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := cmd.Output()
		done <- result{out: out, err: err}
	}()
	select {
	case res := <-done:
		cancel()
		text := strings.TrimSpace(string(res.out))
		return text, res.err == nil && text != ""
	case <-ctx.Done():
		cancel()
		return "", false
	}
}

// parseLstart parses a UTC ps lstart timestamp into centiseconds since the Unix epoch.
func parseLstart(text string) (int64, bool) {
	for _, layout := range []string{"Mon Jan _2 15:04:05 2006", "Mon _2 Jan 15:04:05 2006", "Mon Jan _2 15:04:05 MST 2006"} {
		if t, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
			return t.UnixNano() / 1e7, true
		}
	}
	return 0, false
}

// StartTime returns the process start timestamp in centiseconds via ps.
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	text, ok := psOutput([]string{"-o", "lstart=", "-p", strconv.Itoa(pid)}, "LC_ALL=C", "TZ=UTC")
	if !ok {
		return 0, false
	}
	return parseLstart(text)
}

// Zombie reports whether pid is a zombie process.
func Zombie(pid int) bool {
	if pid <= 0 {
		return false
	}
	text, ok := psOutput([]string{"-o", "stat=", "-p", strconv.Itoa(pid)})
	return ok && strings.HasPrefix(text, "Z")
}

// Standing reports whether pid is alive (non-zombie), its start time, and whether start time was readable.
func Standing(pid int) (bool, int64, bool) {
	if !Running(pid) {
		return false, 0, false
	}
	if text, ok := psOutput([]string{"-o", "stat=,lstart=", "-p", strconv.Itoa(pid)}, "LC_ALL=C", "TZ=UTC"); ok {
		fields := strings.Fields(text)
		if len(fields) > 0 && strings.HasPrefix(fields[0], "Z") {
			return false, 0, false
		}
		if len(fields) > 1 {
			if start, ok := parseLstart(strings.Join(fields[1:], " ")); ok {
				return true, start, true
			}
		}
	}
	if Zombie(pid) {
		return false, 0, false
	}
	start, ok := StartTime(pid)
	return true, start, ok
}
