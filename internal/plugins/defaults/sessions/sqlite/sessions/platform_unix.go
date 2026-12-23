//go:build !windows

package sessions

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// createFlags prevents symlink following when creating new database files.
const createFlags = syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// Timing constants for reaping idle orphan servers: grace periods after SIGTERM and SIGKILL, and poll interval.
const (
	reapGrace = 1500 * time.Millisecond
	reapLook  = 50 * time.Millisecond
)

// access reports why the current user cannot read and write path, or nil if accessible.
func access(path string) error {
	return syscall.Access(path, 0x2|0x4)
}

// identity returns device and inode numbers for path, or (0, 0) if unavailable or zeroed (e.g., network filesystems).
func identity(_ string, info fs.FileInfo) (uint64, uint64) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Dev != 0 && stat.Ino != 0 {
		return uint64(stat.Dev), uint64(stat.Ino)
	}
	return 0, 0
}

// clockTicksKey is AT_CLKTCK in the Linux auxiliary vector, giving /proc stat clock ticks per second.
const clockTicksKey = 17

// tcpStates returns the map from /proc hex TCP state codes to psutil state names.
var tcpStates = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1", "05": "FIN_WAIT2", "06": "TIME_WAIT", "07": "CLOSE",
		"08": "CLOSE_WAIT", "09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING",
	}
})

// reapOrphans terminates idle orphan icebath server processes holding path so index rebuilds can proceed, returning signaled PIDs.
// Checks Linux /proc/<pid> stat, live records, and sockets, verifying start time before signaling. No-op outside Linux.
func (s *store) reapOrphans(path string, holders []holder, age time.Duration) []int {
	if runtime.GOOS != "linux" && runtime.GOOS != "android" {
		return nil
	}
	pids := reapCandidates(path, holders)
	if len(pids) == 0 {
		return nil
	}
	records := running.List(s.config.Dir())
	var candidates []reapTarget
	for _, pid := range pids {
		target, ok := reapTargetOf(pid)
		if !ok {
			continue
		}
		states, ok := socketStates(pid)
		if ok && sqlitex.IdleOrphan(target.parent, target.age, age, s.orphanServer(records, pid), states) {
			candidates = append(candidates, target)
		}
	}
	var signalled []reapTarget
	for _, target := range candidates {
		if target.same() && syscall.Kill(target.pid, syscall.SIGTERM) == nil {
			signalled = append(signalled, target)
		}
	}
	if len(signalled) == 0 {
		return nil
	}
	if alive := awaitGone(signalled, reapGrace); len(alive) > 0 {
		for _, target := range alive {
			if target.same() {
				syscall.Kill(target.pid, syscall.SIGKILL)
			}
		}
		awaitGone(alive, reapGrace)
	}
	ended := make([]int, len(signalled))
	for i, target := range signalled {
		ended[i] = target.pid
	}
	return ended
}

// reapCandidates returns deduplicated PIDs verified via sqlitex.ConcreteHolders to hold path (following symlinks) or its logs.
func reapCandidates(path string, holders []holder) []int {
	held := make([]sqlitex.SidecarHolder, len(holders))
	for i, h := range holders {
		held[i] = sqlitex.SidecarHolder{PID: h.pid, Target: h.target}
	}
	return sqlitex.ConcreteHolders(fsx.Resolved(path), held)
}

// orphanServer reports whether pid is a live detached icebath server serving no window with an exited parent process.
func (s *store) orphanServer(records []running.Process, pid int) bool {
	at := slices.IndexFunc(records, func(p running.Process) bool { return p.PID == pid })
	if at < 0 {
		return false
	}
	record := records[at]
	return record.Purpose == running.AsServer && len(record.Windows) == 0 && record.Spawner != "" && !s.alive(record.Spawner)
}

// reapTarget holds /proc/<pid>/stat metadata (pid, ppid, start ticks, elapsed duration).
type reapTarget struct {
	pid, parent int
	start       int64
	age         time.Duration
}

// reapTargetOf reads /proc/<pid>/stat and computes elapsed duration, returning false for unreadable or zombie processes.
func reapTargetOf(pid int) (reapTarget, bool) {
	fields, ok := statOf(pid)
	if !ok {
		return reapTarget{}, false
	}
	parent, err := strconv.Atoi(fields[1])
	if err != nil {
		return reapTarget{}, false
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil || start < 0 {
		return reapTarget{}, false
	}
	up, ok := sinceBoot()
	if !ok {
		return reapTarget{}, false
	}
	ticks, ok := clockTicks()
	if !ok {
		return reapTarget{}, false
	}
	started := time.Duration(start/ticks)*time.Second + time.Duration(start%ticks)*time.Second/time.Duration(ticks)
	return reapTarget{pid: pid, parent: parent, start: start, age: up - started}, true
}

// same reports whether pid still refers to the same live non-zombie process via its start time.
func (t reapTarget) same() bool {
	fields, ok := statOf(t.pid)
	if !ok {
		return false
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	return err == nil && start == t.start
}

// statOf parses /proc/<pid>/stat fields after the command name (state, ppid, start ticks), returning false for zombies or malformed stats.
func statOf(pid int) ([]string, bool) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return nil, false
	}
	end := bytes.LastIndexByte(data, ')')
	if end < 0 {
		return nil, false
	}
	fields := strings.Fields(string(data[end+1:]))
	if len(fields) < 20 || fields[0] == "Z" || fields[0] == "X" {
		return nil, false
	}
	return fields, true
}

// sinceBoot returns system uptime from /proc/uptime, or false if unreadable. The seconds and their fraction are read as whole
// numbers: a float holds a value such as 68563.90 a nanosecond short, and a process started within the current clock tick then
// looked younger than zero.
func sinceBoot() (time.Duration, bool) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(fields[0], ".")
	seconds, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || seconds < 0 {
		return 0, false
	}
	var nanos int64
	if fraction != "" {
		fraction = fraction[:min(len(fraction), 9)]
		part, err := strconv.ParseUint(fraction, 10, 32)
		if err != nil {
			return 0, false
		}
		nanos = int64(part)
		for range 9 - len(fraction) {
			nanos *= 10
		}
	}
	return time.Duration(seconds)*time.Second + time.Duration(nanos), true
}

// clockTicks returns kernel clock ticks per second from the process auxiliary vector, or false if unavailable.
func clockTicks() (int64, bool) {
	vector, err := unix.Auxv()
	if err != nil {
		return 0, false
	}
	for _, entry := range vector {
		if entry[0] == clockTicksKey && entry[1] > 0 {
			return int64(entry[1]), true
		}
	}
	return 0, false
}

// socketStates reads /proc/<pid> TCP and UDP socket states by matching socket inodes against IPv4/IPv6 proc tables.
func socketStates(pid int) ([]string, bool) {
	root := filepath.Join("/proc", strconv.Itoa(pid))
	fds, err := os.ReadDir(filepath.Join(root, "fd"))
	if err != nil {
		return nil, false
	}
	sockets := map[string]bool{}
	for _, fd := range fds {
		target, err := os.Readlink(filepath.Join(root, "fd", fd.Name()))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			return nil, false
		}
		if inode, ok := strings.CutPrefix(target, "socket:["); ok {
			sockets[strings.TrimSuffix(inode, "]")] = true
		}
	}
	var states []string
	for _, table := range []string{"tcp", "tcp6", "udp", "udp6"} {
		data, err := os.ReadFile(filepath.Join(root, "net", table))
		switch {
		case strings.HasSuffix(table, "6") && errors.Is(err, fs.ErrNotExist):
			// Skip IPv6 proc tables on kernels without IPv6 support.
			continue
		case err != nil:
			return nil, false
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			// Field 4 is connection state and field 10 is socket inode.
			fields := strings.Fields(line)
			if len(fields) < 10 || !sockets[fields[9]] {
				continue
			}
			if strings.HasPrefix(table, "udp") {
				states = append(states, "NONE")
				continue
			}
			state, ok := tcpStates()[fields[3]]
			if !ok {
				return nil, false
			}
			states = append(states, state)
		}
	}
	return states, true
}

// awaitGone polls targets up to grace using reapLook and returns those still alive.
func awaitGone(targets []reapTarget, grace time.Duration) []reapTarget {
	until := time.Now().Add(grace)
	for {
		alive := slices.DeleteFunc(slices.Clone(targets), func(t reapTarget) bool { return !t.same() })
		if len(alive) == 0 || !time.Now().Before(until) {
			return alive
		}
		time.Sleep(reapLook)
	}
}
