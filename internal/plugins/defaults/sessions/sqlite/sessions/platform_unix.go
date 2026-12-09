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
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// Flags a new database file is made with, refusing a link planted in its place
const createFlags = syscall.O_NOFOLLOW | syscall.O_CLOEXEC

// How long the reap of idle orphans waits for the processes it signalled to end, after the request to end and again after the kill, and
// the pause between its looks
const (
	reapGrace = 1500 * time.Millisecond
	reapLook  = 50 * time.Millisecond
)

// Why this user may not read and write the path, nil when it may
func access(path string) error {
	return syscall.Access(path, 0x2|0x4)
}

// Device and inode of the file, which tell one file from another put in its place. Zeros when the file system reports zero for either,
// as some network file systems do, so the pair is unknown and tells nothing about a replacement
func identity(_ string, info fs.FileInfo) (uint64, uint64) {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok && stat.Dev != 0 && stat.Ino != 0 {
		return uint64(stat.Dev), uint64(stat.Ino)
	}
	return 0, 0
}

// clockTicksKey is AT_CLKTCK, the entry of the auxiliary vector the kernel hands every process that says how many clock ticks make one
// second in the start times /proc gives
const clockTicksKey = 17

// tcpStates names the states the connection tables of /proc give in hex, with the names psutil gives them
var tcpStates = map[string]string{
	"01": "ESTABLISHED", "02": "SYN_SENT", "03": "SYN_RECV", "04": "FIN_WAIT1", "05": "FIN_WAIT2", "06": "TIME_WAIT", "07": "CLOSE",
	"08": "CLOSE_WAIT", "09": "LAST_ACK", "0A": "LISTEN", "0B": "CLOSING",
}

// reapOrphans ends the icebath servers among the holders of the database at path that an ended icebath left running and that sit idle, so
// they no longer keep the search index from its rebuild, and returns the pids it signalled (upstream _reap_inactive_orphan_desktop_holders).
// The candidates are the holders sqlitex.ConcreteHolders proves hold the database or one of its logs, compared with the database path
// with every link followed, the way /proc names an open file. A candidate is ended only when sqlitex.IdleOrphan holds for its facts: its
// parent and how long it has run, from /proc/<pid>/stat, whether its live record in the settings folder says it is a server that an ended
// icebath started and that serves no window, and the states of its sockets. A fact that can't be read keeps the process. Each one is
// asked to end, the ones still running after a short grace are killed, and the reap waits that grace once more. A pid is signalled only
// while its start time says it still names the process the reap read, so a later process given the pid is never ended. Only the Linux
// kernel tells these facts, Android's included, so elsewhere it ends nothing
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

// reapCandidates returns the pids, each once, that sqlitex.ConcreteHolders proves hold the database at path or one of its logs among the
// holders a scan found (upstream _concrete_state_db_holder_pids). The path is compared with every link followed, because /proc names an
// open file by the path its links lead to, so a settings folder reached through a link still has its holders. An entry for what the scan
// could not inspect names no file and is never one
func reapCandidates(path string, holders []holder) []int {
	held := make([]sqlitex.SidecarHolder, len(holders))
	for i, h := range holders {
		held[i] = sqlitex.SidecarHolder{PID: h.pid, Target: h.target}
	}
	return sqlitex.ConcreteHolders(fsx.Resolved(path), held)
}

// orphanServer reports whether the live record of the process with the pid among the records says it is an icebath server that another
// icebath started for itself and that serves no window, while the icebath that started it has ended: the server a window leaves behind
// when it quits. A process without a live record is no such server
func (s *store) orphanServer(records []running.Process, pid int) bool {
	at := slices.IndexFunc(records, func(p running.Process) bool { return p.PID == pid })
	if at < 0 {
		return false
	}
	record := records[at]
	return record.Purpose == running.AsServer && len(record.Windows) == 0 && record.Spawner != "" && !s.alive(record.Spawner)
}

// reapTarget is what the reap reads of a holder from /proc/<pid>/stat: its pid, its parent, its start in clock ticks after boot, which
// tells it from a later process given the same pid, and how long it has run
type reapTarget struct {
	pid, parent int
	start       int64
	age         time.Duration
}

// reapTargetOf reads the process with the pid from its stat file, with its age from its start and the time since boot. False when a fact
// can't be read, and for a process that ended and waits for its parent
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

// same reports whether the pid still names the process the reap read, by its start time. A process that ended, one that waits for its
// parent after it ended, and a later process given the pid are not
func (t reapTarget) same() bool {
	fields, ok := statOf(t.pid)
	if !ok {
		return false
	}
	start, err := strconv.ParseInt(fields[19], 10, 64)
	return err == nil && start == t.start
}

// statOf returns the fields of the stat file of the process with the pid that follow its command name, read after the last parenthesis
// because the name may hold spaces and parentheses: the state first, the parent second and the start in clock ticks after boot twentieth.
// False when the file can't be read or is cut short, and for a process that ended and waits for its parent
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

// sinceBoot returns the time since the system booted, the first figure of /proc/uptime, on the clock the start times of processes count
// on, and false when it can't be read
func sinceBoot() (time.Duration, bool) {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0, false
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, false
	}
	seconds, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || seconds < 0 {
		return 0, false
	}
	return time.Duration(seconds * float64(time.Second)), true
}

// clockTicks returns how many clock ticks make one second in the start times /proc gives, from the auxiliary vector the kernel handed
// this process, and false when the vector does not say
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

// socketStates returns the state of each TCP and UDP socket over IPv4 and IPv6 that the process holds open, read from the connection
// tables of its network namespace and matched to its sockets by inode, as psutil lists the internet connections of a process: a TCP
// socket by the name of its state, ESTABLISHED for one a client uses, and a UDP socket as NONE. False when its open files or a table can't
// be read, or a table gives a state that has no name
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
			// A kernel without IPv6 has no table for it
			continue
		case err != nil:
			return nil, false
		}
		for _, line := range strings.Split(string(data), "\n")[1:] {
			// The fourth field is the state and the tenth is the socket's inode
			fields := strings.Fields(line)
			if len(fields) < 10 || !sockets[fields[9]] {
				continue
			}
			if strings.HasPrefix(table, "udp") {
				states = append(states, "NONE")
				continue
			}
			state, ok := tcpStates[fields[3]]
			if !ok {
				return nil, false
			}
			states = append(states, state)
		}
	}
	return states, true
}

// awaitGone waits up to grace for the processes to end, looking every reapLook, and returns those whose pid still names them then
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
