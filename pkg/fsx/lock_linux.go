//go:build linux

package fsx

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// lifeOf checks whether pid has exited (including zombies) and parses its start time in clock ticks from /proc/<pid>/stat field 22.
// Parsing starts after the final ')' because comm in field 2 can contain spaces and parentheses.
func lifeOf(pid int) (ended bool, start int64, known bool) {
	if processGone(pid) {
		return true, 0, false
	}
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false, 0, false
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return false, 0, false
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) > 0 {
		switch fields[0] {
		case "Z", "X", "x":
			return true, 0, false
		}
	}
	if len(fields) < 20 {
		return false, 0, false
	}
	start, err = strconv.ParseInt(fields[19], 10, 64)
	return false, start, err == nil
}

// namespace returns the Linux PID namespace inode and kernel boot ID, scoping PID uniqueness.
func namespace() (string, bool) {
	var inode, boot string
	if link, err := os.Readlink("/proc/self/ns/pid"); err == nil {
		open, shut := strings.IndexByte(link, '['), strings.LastIndexByte(link, ']')
		if open >= 0 && shut > open+1 {
			if _, err := strconv.ParseUint(link[open+1:shut], 10, 64); err == nil {
				inode = link[open+1 : shut]
			}
		}
	}
	if data, err := os.ReadFile("/proc/sys/kernel/random/boot_id"); err == nil {
		boot = string(bytes.TrimSpace(data))
	}
	if inode == "" && boot == "" {
		return "", true
	}
	return inode + ":" + boot, true
}

// openRecord opens the lock file at path for recorded locking.
func openRecord(path string) (*os.File, error) { return openLock(path) }

// discard unlinks path so a new lock file can be created while any inherited descriptor retains the old inode.
func discard(path string) error { return os.Remove(path) }

// lockedNow reports whether a process holds the lock at path. Linux reports an flock lock only to a request for the lock: the fcntl
// lock queries never see flock locks, and /proc/locks leaves out every lock held by a process outside the reader's PID namespace, while
// this question is asked only about such holders. So the lock is tried without a stamp and released at once (Locked), and a lock file
// that cannot be tried counts as held.
func lockedNow(_ *os.File, path string) bool {
	held, err := Locked(path)
	return held || err != nil
}
