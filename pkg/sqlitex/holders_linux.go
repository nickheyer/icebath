//go:build linux

package sqlitex

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// foreignScan is the scan Foreign runs on Linux, through /proc. Every open file of every other process is read twice: the path the link
// names, and the identity of the file behind it. A file counts when its identity is that of the database or one of its files now, or when
// its path names one of them with the mark of a removed name and it lies on the database's device, which is a generation of the file
// that the path no longer names. The identity decides and the path alone never does: OpenZFS marks live files removed, and a process in
// another mount namespace names the database by another path. A process or a file that ends during the scan holds nothing. One whose
// look fails another way is an unsure entry: always for a file whose path names the database, and otherwise when suspect reports that
// the process may hold it
func foreignScan(path string, suspect func(pid int) bool, stop *atomic.Bool) []Holder {
	var out []Holder
	family := foreignFamily(path)
	named := map[string]bool{}
	watched := map[[2]uint64]bool{}
	var device uint64
	known := false
	for i, name := range family {
		named[name] = true
		dev, ino, err := foreignIdentity(name)
		if err != nil {
			if !foreignGone(err) {
				out = append(out, Holder{Unsure: true, Target: fmt.Sprintf("the file %s can't be looked at: %v", name, err)})
			}
			continue
		}
		// A member of unknown identity stays named, yet enters no identity set, and a database of unknown identity leaves the device
		// unknown, so neither rule can match an open file to it
		if !foreignKnown(dev, ino) {
			continue
		}
		watched[[2]uint64{dev, ino}] = true
		if i == 0 {
			device, known = dev, true
		}
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return append(out, Holder{Unsure: true, Target: fmt.Sprintf("the list of processes in /proc can't be read: %v", err)})
	}
	own := os.Getpid()
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == own {
			continue
		}
		if stop.Load() {
			return out
		}
		dir := filepath.Join("/proc", entry.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			if !foreignGone(err) && suspect(pid) {
				out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("the files %s has open can't be read: %v", Describe(pid),
					err)})
			}
			continue
		}
		for _, fd := range fds {
			if stop.Load() {
				return out
			}
			link := filepath.Join(dir, fd.Name())
			target, err := os.Readlink(link)
			if err != nil {
				if !foreignGone(err) && suspect(pid) {
					out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("the open file %s of %s can't be read: %v", link,
						Describe(pid), err)})
				}
				continue
			}
			names := named[foreignCanonical(target)]
			dev, ino, err := foreignIdentity(link)
			if err != nil {
				if !foreignGone(err) && (names || suspect(pid)) {
					out = append(out, Holder{PID: pid, Unsure: true, Target: fmt.Sprintf("the open file %s of %s can't be looked at: %v",
						target, Describe(pid), err)})
				}
				continue
			}
			if watched[[2]uint64{dev, ino}] || names && strings.HasSuffix(target, foreignDeleted) && known && dev == device {
				out = append(out, Holder{PID: pid, Target: target})
			}
		}
	}
	return out
}

// foreignIdentity returns the device and inode numbers of the file at path, its links followed
func foreignIdentity(path string) (uint64, uint64, error) {
	var st unix.Stat_t
	err := unix.Stat(path, &st)
	for errors.Is(err, unix.EINTR) {
		err = unix.Stat(path, &st)
	}
	if err != nil {
		return 0, 0, err
	}
	return uint64(st.Dev), uint64(st.Ino), nil
}

// foreignCanonical returns the path an open file has in /proc the way the scan compares it with the database's files: the mark of a
// removed name dropped, and cleaned
func foreignCanonical(target string) string {
	return filepath.Clean(strings.TrimSuffix(target, foreignDeleted))
}

// Argv returns the command line of the process, each argument as the process was given it, from /proc. Nil when the system does not
// give it, as for a process that ended or a kernel thread
func Argv(pid int) []string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(data) == 0 {
		return nil
	}
	argv := strings.Split(string(data), "\x00")
	if argv[len(argv)-1] == "" {
		argv = argv[:len(argv)-1]
	}
	if len(argv) == 0 {
		return nil
	}
	return argv
}

// Environ returns the environment of the process from /proc, the first of a repeated name winning. Nil when the system does not give it,
// as for a process of another user
func Environ(pid int) map[string]string {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "environ"))
	if err != nil {
		return nil
	}
	env := map[string]string{}
	for entry := range bytes.SplitSeq(data, []byte{0}) {
		name, value, ok := strings.Cut(string(entry), "=")
		if _, seen := env[name]; ok && name != "" && !seen {
			env[name] = value
		}
	}
	return env
}

// WorkDir returns the working folder of the process from /proc, empty when the system does not give it
func WorkDir(pid int) string {
	dir, err := os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "cwd"))
	if err != nil {
		return ""
	}
	return foreignCanonical(dir)
}

// WriteLocks describes each write lock the kernel lists in /proc/locks on the database at path or a file beside it, naming the process
// that holds it and what SQLite takes that byte range for: such as PID 123 (icebath server) has the WAL write lock on sessions.db-shm.
// The second result is false when the lock table can't be read
func WriteLocks(path string) ([]string, bool) {
	files := map[[2]uint64]string{}
	for _, name := range foreignFamily(path) {
		if dev, ino, err := foreignIdentity(name); err == nil && foreignKnown(dev, ino) {
			files[[2]uint64{dev, ino}] = filepath.Base(name)
		}
	}
	data, err := os.ReadFile("/proc/locks")
	if err != nil {
		return nil, false
	}
	var out []string
	for line := range strings.Lines(string(data)) {
		// Fields: the number, the kind of lock, ADVISORY, READ or WRITE, the owner's pid, major:minor:inode, the first byte and the last
		// one. A waiter's line has -> after its number, which shifts its fields so it is never read as a holder
		fields := strings.Fields(line)
		if len(fields) < 8 || fields[3] != "WRITE" {
			continue
		}
		parts := strings.Split(fields[5], ":")
		if len(parts) != 3 {
			continue
		}
		major, majorErr := strconv.ParseUint(parts[0], 16, 32)
		minor, minorErr := strconv.ParseUint(parts[1], 16, 32)
		ino, inoErr := strconv.ParseUint(parts[2], 10, 64)
		if majorErr != nil || minorErr != nil || inoErr != nil {
			continue
		}
		file, ok := files[[2]uint64{unix.Mkdev(uint32(major), uint32(minor)), ino}]
		if !ok {
			continue
		}
		start, err := strconv.ParseInt(fields[6], 10, 64)
		if err != nil {
			continue
		}
		owner := "An open file description lock, whose owner the kernel does not name,"
		if pid, err := strconv.Atoi(fields[4]); err == nil && pid > 0 {
			owner = Describe(pid)
		}
		out = append(out, fmt.Sprintf("%s has the %s lock on %s", owner, foreignLockKind(file, start, fields[7]), file))
	}
	return out, true
}

// foreignLockKind names what SQLite takes a byte range of the database or of its shared memory for, from its first byte, end being the
// last byte as /proc/locks writes it
func foreignLockKind(file string, start int64, end string) string {
	if strings.HasSuffix(file, "-shm") {
		switch {
		case start == 120:
			return "WAL write"
		case start == 121:
			return "WAL checkpoint"
		case start == 122:
			return "WAL recover"
		case start >= 123 && start <= 127:
			return fmt.Sprintf("WAL read slot %d", start-123)
		case start == 128:
			return "shared memory dead-man"
		}
		return fmt.Sprintf("shared memory bytes %d-%s", start, end)
	}
	switch start {
	case pendingByte:
		return "PENDING"
	case pendingByte + 1:
		return "RESERVED"
	case sharedFirst:
		return "SHARED range"
	}
	return fmt.Sprintf("database bytes %d-%s", start, end)
}
