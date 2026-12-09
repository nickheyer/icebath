//go:build linux

package fsx

import (
	"bytes"
	"os"
	"strconv"
	"strings"
)

// lifeOf reports what Linux says about the process with the pid: whether it ended, a zombie counting as ended, and its start time in
// clock ticks since boot, read from field 22 in its stat file. The command name in field 2 may contain spaces and parentheses, so the
// fields are read after the last closing parenthesis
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

// namespace returns where this process's pids are unique on Linux: its pid namespace inode and the kernel's boot id, which together
// identify one namespace among those on every computer. A part that cannot be read stays empty, so the id then matches only an id with
// the same gap, and the id is empty when neither part can be read. The second result is true because Linux always has pid namespaces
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

// openRecord opens the lock file at path for a recorded lock, the way the other locks open theirs
func openRecord(path string) (*os.File, error) { return openLock(path) }

// discard removes the name at path after a dead holder's lock file. The inherited descriptor keeps the old file, which no process opens
// again
func discard(path string) error { return os.Remove(path) }
